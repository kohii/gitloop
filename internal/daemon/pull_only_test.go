package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kohii/gitloop/internal/config"
	"github.com/kohii/gitloop/internal/treewatch"
)

// pullOnlyFixture is a real checkout under pull-only, the bare remote it
// tracks, and a second clone standing in for whoever else pushes there.
type pullOnlyFixture struct {
	remote, checkout, other string
}

func newPullOnlyFixture(t *testing.T) pullOnlyFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+role+"_NAME", "test")
		t.Setenv("GIT_"+role+"_EMAIL", "test@example.invalid")
	}

	root := t.TempDir()
	f := pullOnlyFixture{
		remote:   filepath.Join(root, "remote.git"),
		checkout: filepath.Join(root, "checkout"),
		other:    filepath.Join(root, "other"),
	}
	git(t, root, "init", "-q", "--bare", "-b", "main", f.remote)
	git(t, root, "clone", "-q", f.remote, f.other)
	git(t, f.other, "checkout", "-q", "-B", "main")
	commitFile(t, f.other, "shared.txt", "base\n")
	commitFile(t, f.other, "unrelated.txt", "base\n")
	git(t, f.other, "push", "-q", "origin", "main")
	git(t, root, "clone", "-q", f.remote, f.checkout)
	return f
}

func (f pullOnlyFixture) advanceUpstream(t *testing.T, name, content string) {
	t.Helper()
	commitFile(t, f.other, name, content)
	git(t, f.other, "push", "-q", "origin", "main")
}

func (f pullOnlyFixture) startDaemon(t *testing.T, interval time.Duration) (status func() RepoStatus) {
	t.Helper()
	cfg, err := config.Parse(fmt.Appendf(nil, `
repositories:
  - path: %s
    workflow:
      type: pull-only
      branch: main
      interval: %s
`, f.checkout, interval))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	statusPath := filepath.Join(shortStateDir(t), "status.json")
	d, err := New(cfg,
		WithLogger(discardLogger()),
		WithStatusPath(statusPath),
		withWatch(func(ctx context.Context, _ string, _ treewatch.Handler) error {
			<-ctx.Done()
			return ctx.Err()
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	return func() RepoStatus {
		sf, err := LoadStatusFile(statusPath)
		if err != nil {
			return RepoStatus{}
		}
		return sf.Repos[f.checkout]
	}
}

// runOneCycle runs the startup cycle to its end and returns what it reported.
func (f pullOnlyFixture) runOneCycle(t *testing.T) RepoStatus {
	t.Helper()
	status := f.startDaemon(t, time.Hour)
	waitFor(t, 10*time.Second, func() bool {
		st := status()
		return st.LastError != "" || !st.LastSuccessfulSyncAt.IsZero()
	})
	return status()
}

// localState renders everything in the checkout that a cycle must leave alone
// unless it fast-forwards.
func (f pullOnlyFixture) localState(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	head, err := os.ReadFile(filepath.Join(f.checkout, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&b, "HEAD %s", head)
	b.WriteString(git(t, f.checkout, "for-each-ref", "refs/heads", "refs/stash"))
	b.WriteString(git(t, f.checkout, "ls-files", "--stage"))
	b.WriteString(git(t, f.checkout, "status", "--porcelain", "-uall"))
	files, err := filepath.Glob(filepath.Join(f.checkout, "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s: %s", filepath.Base(file), content)
	}
	return b.String()
}

func (f pullOnlyFixture) remoteRefs(t *testing.T) string {
	t.Helper()
	return git(t, f.remote, "for-each-ref")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), content)
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", name)
}

func TestPullOnlyLeavesTheRepositoryAlone(t *testing.T) {
	cases := map[string]struct {
		arrange     func(t *testing.T, f pullOnlyFixture)
		wantBlocked string
		// wantError is a part of last_error, or "" for a successful cycle.
		wantError string
	}{
		"in sync with uncommitted work": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				writeFile(t, filepath.Join(f.checkout, "shared.txt"), "editing\n")
				writeFile(t, filepath.Join(f.checkout, "new.txt"), "untracked\n")
			},
		},
		"ahead": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				commitFile(t, f.checkout, "local.txt", "unpushed\n")
			},
		},
		"ahead with uncommitted work": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				commitFile(t, f.checkout, "local.txt", "unpushed\n")
				writeFile(t, filepath.Join(f.checkout, "shared.txt"), "editing\n")
			},
		},
		"diverged": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				commitFile(t, f.checkout, "local.txt", "unpushed\n")
				f.advanceUpstream(t, "shared.txt", "upstream\n")
			},
			wantBlocked: BlockedDiverged,
			wantError:   "diverged",
		},
		"incoming change hits a modified file": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				writeFile(t, filepath.Join(f.checkout, "shared.txt"), "editing\n")
				f.advanceUpstream(t, "shared.txt", "upstream\n")
			},
			wantBlocked: BlockedDirtyBehind,
			wantError:   "shared.txt",
		},
		"incoming change hits a staged file": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				writeFile(t, filepath.Join(f.checkout, "shared.txt"), "editing\n")
				git(t, f.checkout, "add", "shared.txt")
				f.advanceUpstream(t, "shared.txt", "upstream\n")
			},
			wantBlocked: BlockedDirtyBehind,
			wantError:   "shared.txt",
		},
		"incoming change hits an untracked file": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				writeFile(t, filepath.Join(f.checkout, "new.txt"), "untracked\n")
				f.advanceUpstream(t, "new.txt", "upstream\n")
			},
			wantBlocked: BlockedDirtyBehind,
			wantError:   "new.txt",
		},
		"another branch is checked out": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				git(t, f.checkout, "checkout", "-q", "-b", "feature")
				f.advanceUpstream(t, "shared.txt", "upstream\n")
			},
			wantError: `configured branch "main" is not checked out (currently on "feature")`,
		},
		"HEAD is detached": {
			arrange: func(t *testing.T, f pullOnlyFixture) {
				git(t, f.checkout, "checkout", "-q", "--detach")
				f.advanceUpstream(t, "shared.txt", "upstream\n")
			},
			wantError: `configured branch "main" is not checked out (currently on "HEAD")`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPullOnlyFixture(t)
			tc.arrange(t, f)
			local, remote := f.localState(t), f.remoteRefs(t)

			st := f.runOneCycle(t)

			if tc.wantError == "" && st.LastError != "" {
				t.Errorf("LastError = %q, want none", st.LastError)
			}
			if !strings.Contains(st.LastError, tc.wantError) {
				t.Errorf("LastError = %q, want it to contain %q", st.LastError, tc.wantError)
			}
			if st.BlockedReason != tc.wantBlocked {
				t.Errorf("BlockedReason = %q, want %q", st.BlockedReason, tc.wantBlocked)
			}
			if got := f.localState(t); got != local {
				t.Errorf("checkout changed:\n--- before\n%s\n--- after\n%s", local, got)
			}
			if got := f.remoteRefs(t); got != remote {
				t.Errorf("remote refs changed:\n--- before\n%s\n--- after\n%s", remote, got)
			}
		})
	}
}

func TestPullOnlyFastForwardsOnTheIntervalKeepingUncommittedWork(t *testing.T) {
	f := newPullOnlyFixture(t)
	writeFile(t, filepath.Join(f.checkout, "unrelated.txt"), "editing\n")
	git(t, f.checkout, "add", "unrelated.txt")
	writeFile(t, filepath.Join(f.checkout, "new.txt"), "untracked\n")
	uncommitted := git(t, f.checkout, "status", "--porcelain")

	status := f.startDaemon(t, 50*time.Millisecond)
	waitFor(t, 10*time.Second, func() bool { return !status().LastSuccessfulSyncAt.IsZero() })

	f.advanceUpstream(t, "shared.txt", "upstream\n")
	remote := f.remoteRefs(t)
	waitFor(t, 10*time.Second, func() bool {
		return git(t, f.checkout, "rev-parse", "main") == git(t, f.other, "rev-parse", "main")
	})
	waitFor(t, 10*time.Second, func() bool { return status().Phase == PhaseIdle })

	if content, err := os.ReadFile(filepath.Join(f.checkout, "shared.txt")); err != nil || string(content) != "upstream\n" {
		t.Errorf("shared.txt = %q (%v), want the upstream content", content, err)
	}
	if got := git(t, f.checkout, "status", "--porcelain"); got != uncommitted {
		t.Errorf("uncommitted work = %q, want %q", got, uncommitted)
	}
	if got := f.remoteRefs(t); got != remote {
		t.Errorf("remote refs changed:\n--- before\n%s\n--- after\n%s", remote, got)
	}
}
