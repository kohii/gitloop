package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kohii/gitloop/internal/treewatch"
)

// watchFunc watches one working tree, under the contract treewatch documents.
type watchFunc func(ctx context.Context, root string, h treewatch.Handler) error

// changeSignal carries "the working tree changed" from a file watch to its
// repository's loop. It holds one notice at most: a loop busy with a cycle
// needs to know that something changed meanwhile, not how many times.
type changeSignal chan struct{}

func newChangeSignal() changeSignal { return make(changeSignal, 1) }

func (s changeSignal) notify() {
	select {
	case s <- struct{}{}:
	default:
	}
}

// fileWatch keeps one repository's working tree watched. It runs beside the
// repository's loop rather than inside it, so that a watch that can't be
// established costs promptness only: the loop goes on running its interval
// and on-demand cycles.
type fileWatch struct {
	repoPath       string
	watch          watchFunc
	changes        changeSignal
	initialBackoff time.Duration
	maxBackoff     time.Duration
	logger         *slog.Logger
	recorder       *statusRecorder
}

// run watches until ctx is canceled, starting over with exponential backoff
// each time the watch fails.
func (w fileWatch) run(ctx context.Context) {
	backoff := w.initialBackoff
	recovering := false
	for {
		started := time.Now()
		err := w.watchOnce(ctx, recovering)
		if ctx.Err() != nil {
			return
		}
		recovering = true

		// A watch that held for a while is a fresh problem, not one more
		// failure in the same row.
		if time.Since(started) > w.maxBackoff {
			backoff = w.initialBackoff
		}
		w.logger.Error("file watch is down, changes wait for the next interval cycle", "error", err, "retry_in", backoff)
		w.recordError(err.Error())

		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		backoff = min(backoff*2, w.maxBackoff)
	}
}

func (w fileWatch) watchOnce(ctx context.Context, recovering bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	started := time.Now()
	return w.watch(ctx, w.repoPath, treewatch.Handler{
		Ready: func() {
			w.recordError("")
			w.logger.Info("file watch is up", "took", time.Since(started))
			if recovering {
				// Nobody was told about changes made while it was down.
				w.changes.notify()
			}
		},
		Changed: w.changes.notify,
		Logger:  w.logger,
	})
}

func (w fileWatch) recordError(message string) {
	if err := w.recorder.setWatchError(w.repoPath, message); err != nil {
		w.logger.Error("writing status file failed", "error", err)
	}
}
