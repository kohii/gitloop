package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kohii/gitloop/internal/config"
	"github.com/kohii/gitloop/internal/treewatch"
)

// runWatchedLoop runs the loop the way the daemon does, beside a real watch of
// repo.Path that feeds it. It returns what the watch returned.
func runWatchedLoop(ctx context.Context, git GitClient, repo config.Repository, trigger *repoTrigger, hostname string, logger *slog.Logger, recorder *statusRecorder) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	changes := newChangeSignal()
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- treewatch.Watch(ctx, repo.Path, treewatch.Handler{
			Ready:   func() {},
			Changed: changes.notify,
			Logger:  logger,
		})
	}()

	runRepoLoop(ctx, git, repo, changes, trigger, hostname, logger, recorder)
	return <-watchDone
}

// startWatchedRepo runs a commit-only loop over dir against git, with the
// fetch interval out of the way so that only file events can start a cycle.
// The returned stop cancels the loop and waits for it to finish.
func startWatchedRepo(t *testing.T, git GitClient, dir string, settle, maxWait time.Duration) (stop func()) {
	t.Helper()
	repo := config.Repository{
		Path:          dir,
		Settle:        settle,
		MaxWait:       maxWait,
		FetchInterval: time.Hour,
		Mode:          config.ModeCommitOnly,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder, err := newStatusRecorder(filepath.Join(t.TempDir(), "status.json"))
	if err != nil {
		t.Fatalf("newStatusRecorder: %v", err)
	}

	// A watch may report changes made just before it started. Keep the ones the
	// test made while setting dir up out of what it observes.
	time.Sleep(200 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWatchedLoop(ctx, git, repo, nil, "test-host", logger, recorder) }()
	time.Sleep(200 * time.Millisecond) // let the watch come up

	stopped := false
	stop = func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("runRepoLoop after cancel: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("runRepoLoop did not shut down within 2s of context cancellation")
		}
	}
	t.Cleanup(stop)
	return stop
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
}

// TestRunRepoLoopCommitsAtMaxWaitWhileChangesKeepArriving pins max-wait: a
// file that never stops changing must not hold its commit back forever.
func TestRunRepoLoopCommitsAtMaxWaitWhileChangesKeepArriving(t *testing.T) {
	dir := t.TempDir()
	git := &fakeGit{}
	// Settle is far longer than the gap between writes, so only max-wait can
	// be what ran the cycle.
	startWatchedRepo(t, git, dir, time.Second, 300*time.Millisecond)

	git.markDirty()
	started := time.Now()
	for git.commitCount() == 0 {
		if time.Since(started) > 3*time.Second {
			t.Fatal("no commit while changes kept arriving, want one at max-wait")
		}
		writeFile(t, filepath.Join(dir, "a.md"), time.Now().String())
		time.Sleep(20 * time.Millisecond)
	}
	if got := time.Since(started); got < 250*time.Millisecond {
		t.Errorf("committed after %v, want the 300ms max-wait to have been waited out", got)
	}
}

// TestRunRepoLoopIgnoresGitDirectories pins what keeps gitloop from being its
// own trigger: its commits write under .git, and so do the commits of a
// repository nested in the watched one.
func TestRunRepoLoopIgnoresGitDirectories(t *testing.T) {
	dir := t.TempDir()
	gitDirs := []string{filepath.Join(dir, ".git"), filepath.Join(dir, "nested", ".git")}
	for _, gitDir := range gitDirs {
		mkdirAll(t, filepath.Join(gitDir, "refs"))
	}
	git := &fakeGit{}
	startWatchedRepo(t, git, dir, 20*time.Millisecond, time.Second)
	git.markDirty()

	for _, gitDir := range gitDirs {
		writeFile(t, filepath.Join(gitDir, "index"), "x")
		writeFile(t, filepath.Join(gitDir, "refs", "main"), "x")
		mkdirAll(t, filepath.Join(gitDir, "objects", "ab"))
	}
	time.Sleep(400 * time.Millisecond)
	if got := git.commitCount(); got != 0 {
		t.Fatalf("commit count after writes under .git = %d, want 0", got)
	}

	// The silence above only means something if the watch was live.
	writeFile(t, filepath.Join(dir, "nested", "a.md"), "x")
	waitFor(t, 2*time.Second, func() bool { return git.commitCount() == 1 })
}

// TestRunRepoLoopSeesChangesInsideNewDirectories pins that the watch follows
// the tree as it grows, not only the directories it started with.
func TestRunRepoLoopSeesChangesInsideNewDirectories(t *testing.T) {
	dir := t.TempDir()
	git := &fakeGit{}
	startWatchedRepo(t, git, dir, 20*time.Millisecond, time.Second)

	mkdirAll(t, filepath.Join(dir, "new", "deeper"))
	// Let the mkdir's own cycle pass while the tree is still clean, so the
	// commit below can only come from the write inside.
	time.Sleep(300 * time.Millisecond)
	git.markDirty()
	time.Sleep(100 * time.Millisecond)
	if got := git.commitCount(); got != 0 {
		t.Fatalf("commit count before the write = %d, want 0", got)
	}

	writeFile(t, filepath.Join(dir, "new", "deeper", "a.md"), "x")
	waitFor(t, 2*time.Second, func() bool { return git.commitCount() == 1 })
}

// openFDs counts this process's open file descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("counting open file descriptors: %v", err)
	}
	return len(entries)
}

// TestRunRepoLoopReleasesTheWatchOnCancel pins that stopping a loop gives
// back every descriptor its watch opened.
func TestRunRepoLoopReleasesTheWatchOnCancel(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		mkdirAll(t, filepath.Join(dir, name))
		writeFile(t, filepath.Join(dir, name, "f"), "x")
	}
	before := openFDs(t)
	stop := startWatchedRepo(t, &fakeGit{}, dir, 20*time.Millisecond, time.Second)
	if during := openFDs(t); during <= before {
		t.Fatalf("open descriptors while watching = %d, before = %d; the watch never opened", during, before)
	}
	stop()
	waitFor(t, 2*time.Second, func() bool { return openFDs(t) <= before })
}
