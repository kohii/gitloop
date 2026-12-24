package treewatch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type watchFunc func(ctx context.Context, root string, h Handler) error

// implementations are held to one contract, whichever of them this platform's
// Watch is.
var implementations = map[string]watchFunc{
	"native":   Watch,
	"fsnotify": watchFSNotify,
}

// running is one watch started by startWatch.
type running struct {
	t       *testing.T
	changes chan struct{}
	done    chan error
	cancel  context.CancelFunc
}

// startWatch starts watch on root and returns once it is ready.
func startWatch(t *testing.T, watch watchFunc, root string) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{t: t, changes: make(chan struct{}, 1), done: make(chan error, 1), cancel: cancel}
	ready := make(chan struct{})
	go func() {
		r.done <- watch(ctx, root, Handler{
			Ready: func() { close(ready) },
			Changed: func() {
				select {
				case r.changes <- struct{}{}:
				default:
				}
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	}()
	t.Cleanup(cancel)
	select {
	case <-ready:
	case err := <-r.done:
		t.Fatalf("watch did not start: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("watch was not ready within 10s")
	}
	return r
}

func (r *running) expectChange(what string) {
	r.t.Helper()
	select {
	case <-r.changes:
	case <-time.After(3 * time.Second):
		r.t.Fatalf("%s was not reported", what)
	}
}

func (r *running) expectQuiet(what string) {
	r.t.Helper()
	select {
	case <-r.changes:
		r.t.Fatalf("%s was reported as a change", what)
	case <-time.After(300 * time.Millisecond):
	}
}

// settle waits until changes made so far have stopped being reported.
func (r *running) settle() {
	for {
		select {
		case <-r.changes:
		case <-time.After(200 * time.Millisecond):
			return
		}
	}
}

func (r *running) stop() {
	r.t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Fatalf("watch returned %v on cancellation, want nil", err)
		}
	case <-time.After(3 * time.Second):
		r.t.Fatal("watch did not return within 3s of cancellation")
	}
}

func write(t *testing.T, elem ...string) {
	t.Helper()
	path := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(time.Now().String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("counting open file descriptors: %v", err)
	}
	return len(entries)
}

func TestWatchReportsChangesOutsideGitDirectories(t *testing.T) {
	for name, watch := range implementations {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".git", "HEAD")
			write(t, root, "nested", ".git", "HEAD")
			write(t, root, "a.md")
			r := startWatch(t, watch, root)
			r.settle()

			write(t, root, "a.md")
			r.expectChange("an edit")
			r.settle()

			write(t, root, ".git", "index")
			write(t, root, ".git", "refs", "heads", "main")
			write(t, root, "nested", ".git", "index")
			r.expectQuiet("a write under .git")

			write(t, root, "nested", "b.md")
			r.expectChange("a new file")
			r.settle()

			write(t, root, "new", "deeper", "c.md")
			r.expectChange("a new directory")
			r.settle()
			write(t, root, "new", "deeper", "c.md")
			r.expectChange("an edit in a directory created while watching")

			r.stop()
		})
	}
}

func TestWatchReleasesItsDescriptors(t *testing.T) {
	for name, watch := range implementations {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "a", "b.md")
			// The first watch may open descriptors the process then keeps for
			// good, so the baseline comes after one.
			startWatch(t, watch, root).stop()
			time.Sleep(200 * time.Millisecond)
			before := openFDs(t)

			for range 10 {
				startWatch(t, watch, root).stop()
			}

			// The system closes some of them shortly after the watch ends.
			deadline := time.Now().Add(3 * time.Second)
			for openFDs(t) > before {
				if time.Now().After(deadline) {
					t.Fatalf("open descriptors after ten watches = %d, want at most %d", openFDs(t), before)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

func TestWatchFailsOnAMissingRoot(t *testing.T) {
	for name, watch := range implementations {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := watch(ctx, filepath.Join(t.TempDir(), "missing"), Handler{
				Ready:   func() { t.Error("a watch on a missing directory reported being ready") },
				Changed: func() {},
				Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err == nil {
				t.Error("watching a missing directory returned nil, want an error")
			}
		})
	}
}

// TestWatchFailsWhenTheRootGoesAway keeps a watch from staying up on a
// directory that is no longer the repository, where it would report nothing.
func TestWatchFailsWhenTheRootGoesAway(t *testing.T) {
	waysToGo := map[string]func(root string) error{
		"renamed": func(root string) error { return os.Rename(root, root+".old") },
		"deleted": os.RemoveAll,
	}
	for name, watch := range implementations {
		for how, goAway := range waysToGo {
			t.Run(name+" "+how, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "repo")
				write(t, root, "a.md")
				r := startWatch(t, watch, root)
				if err := goAway(root); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-r.done:
					if !errors.Is(err, errRootMoved) {
						t.Errorf("watch returned %v, want errRootMoved", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("watch kept running without its root")
				}
			})
		}
	}
}

func TestInsideGitDir(t *testing.T) {
	tests := map[string]struct {
		root, path string
		want       bool
	}{
		"working tree file":          {"/repo", "/repo/a.md", false},
		"root itself":                {"/repo", "/repo", false},
		"git directory":              {"/repo", "/repo/.git", true},
		"file in git directory":      {"/repo", "/repo/.git/refs/heads/main", true},
		"nested git directory":       {"/repo", "/repo/sub/.git/index", true},
		"similar name":               {"/repo", "/repo/.gitignore", false},
		"git directory above root":   {"/x/.git/tree", "/x/.git/tree/a.md", false},
		"path not spelled like root": {"/repo", "/real/repo/.git/index", true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := insideGitDir(tt.root, tt.path); got != tt.want {
				t.Errorf("insideGitDir(%q, %q) = %v, want %v", tt.root, tt.path, got, tt.want)
			}
		})
	}
}
