package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kohii/gitloop/internal/config"
	"github.com/kohii/gitloop/internal/treewatch"
)

func watchErrorOf(t *testing.T, statusPath, repoPath string) string {
	t.Helper()
	sf, err := LoadStatusFile(statusPath)
	if err != nil {
		t.Fatalf("LoadStatusFile: %v", err)
	}
	return sf.Repos[repoPath].WatchError
}

// TestDaemonKeepsCommittingWhileTheFileWatchCannotStart pins that the watch is
// an accelerator, not a precondition: the interval and `gitloop sync` still
// commit without it, and their success does not hide that it is down.
func TestDaemonKeepsCommittingWhileTheFileWatchCannotStart(t *testing.T) {
	tests := map[string]struct {
		fetchInterval time.Duration
		ask           func(t *testing.T, socketPath string)
	}{
		"interval": {
			fetchInterval: 50 * time.Millisecond,
			ask:           func(*testing.T, string) {},
		},
		"on demand": {
			fetchInterval: time.Hour,
			ask: func(t *testing.T, socketPath string) {
				if _, err := RequestSync(socketPath, nil); err != nil {
					t.Fatalf("RequestSync: %v", err)
				}
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			git := &fakeGit{}
			git.markDirty()
			statusPath := filepath.Join(shortStateDir(t), "status.json")
			d, err := New(
				&config.Config{Repositories: []config.Repository{{
					Path:          dir,
					Settle:        10 * time.Millisecond,
					MaxWait:       time.Second,
					FetchInterval: tt.fetchInterval,
					Mode:          config.ModeCommitOnly,
				}}},
				WithLogger(discardLogger()),
				WithStatusPath(statusPath),
				withGitFactory(func(string) GitClient { return git }),
				withWatch(func(context.Context, string, treewatch.Handler) error {
					return errors.New("too many open files")
				}),
				withBackoff(20*time.Millisecond, 20*time.Millisecond),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- d.Run(ctx) }()

			waitFor(t, 2*time.Second, func() bool { return watchErrorOf(t, statusPath, dir) != "" })
			tt.ask(t, filepath.Join(filepath.Dir(statusPath), controlSocketName))
			waitFor(t, 2*time.Second, func() bool { return git.commitCount() == 1 })
			waitFor(t, 2*time.Second, func() bool {
				sf, err := LoadStatusFile(statusPath)
				return err == nil && !sf.Repos[dir].LastSuccessfulSyncAt.IsZero()
			})
			if got := watchErrorOf(t, statusPath, dir); got != "too many open files" {
				t.Errorf("watch_error after a successful cycle = %q, want it to stay", got)
			}

			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Run returned error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Run did not shut down within 2s of context cancellation")
			}
		})
	}
}

// TestFileWatchRecoversFromEveryKindOfFailure walks one watch through failing
// to start, panicking, and dying midway, then checks that it ends up watching
// again, says so in the status, and asks for a cycle to cover the gap.
func TestFileWatchRecoversFromEveryKindOfFailure(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), "status.json")
	recorder, err := newStatusRecorder(statusPath)
	if err != nil {
		t.Fatalf("newStatusRecorder: %v", err)
	}

	attempts := make(chan int, 10)
	breakMidway := make(chan struct{})
	attempt := 0
	changes := newChangeSignal()
	w := fileWatch{
		repoPath: "/notes",
		watch: func(ctx context.Context, _ string, h treewatch.Handler) error {
			attempt++
			attempts <- attempt
			switch attempt {
			case 1:
				return errors.New("cannot start")
			case 2:
				panic("boom")
			case 3:
				h.Ready()
				<-breakMidway
				return errors.New("died midway")
			default:
				h.Ready()
				<-ctx.Done()
				return nil
			}
		},
		changes:        changes,
		initialBackoff: 10 * time.Millisecond,
		maxBackoff:     10 * time.Millisecond,
		logger:         discardLogger(),
		recorder:       recorder,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()

	expectRecovery := func(wantAttempt int) {
		t.Helper()
		waitFor(t, 2*time.Second, func() bool { return len(attempts) == wantAttempt })
		select {
		case <-changes:
		case <-time.After(2 * time.Second):
			t.Fatal("recovering did not announce a change, so edits made meanwhile would wait")
		}
		if got := watchErrorOf(t, statusPath, "/notes"); got != "" {
			t.Errorf("watch_error once the watch is back = %q, want it cleared", got)
		}
	}

	expectRecovery(3)
	close(breakMidway)
	expectRecovery(4)

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the file watch did not stop on cancellation")
	}
}

// TestFileWatchBackoffGrowsToItsLimit keeps a watch that can never start from
// retrying at full speed, since each attempt can be expensive.
func TestFileWatchBackoffGrowsToItsLimit(t *testing.T) {
	recorder, err := newStatusRecorder(filepath.Join(t.TempDir(), "status.json"))
	if err != nil {
		t.Fatalf("newStatusRecorder: %v", err)
	}
	var startedAt []time.Time
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fileWatch{
		repoPath: "/notes",
		watch: func(context.Context, string, treewatch.Handler) error {
			startedAt = append(startedAt, time.Now())
			if len(startedAt) == 5 {
				cancel()
			}
			return errors.New("cannot start")
		},
		changes:        newChangeSignal(),
		initialBackoff: 40 * time.Millisecond,
		maxBackoff:     100 * time.Millisecond,
		logger:         discardLogger(),
		recorder:       recorder,
	}.run(ctx)

	for i, want := range []time.Duration{40, 80, 100, 100} {
		want *= time.Millisecond
		if got := startedAt[i+1].Sub(startedAt[i]); got < want {
			t.Errorf("wait before retry %d = %v, want at least %v", i+1, got, want)
		}
	}
}

func TestSetWatchErrorLeavesAnUnsyncedRepositoryWithoutAnEntry(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), "status.json")
	recorder, err := newStatusRecorder(statusPath)
	if err != nil {
		t.Fatalf("newStatusRecorder: %v", err)
	}
	if err := recorder.setWatchError("/notes", ""); err != nil {
		t.Fatalf("setWatchError: %v", err)
	}
	if _, ok := recorder.file.Repos["/notes"]; ok {
		t.Error("a healthy watch created a status entry, so `gitloop status` would stop saying \"not yet synced\"")
	}
}
