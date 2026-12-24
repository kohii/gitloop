package treewatch

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// TestWatchDescriptorsDoNotGrowWithTheTree pins the reason macOS doesn't use
// fsnotify: on a large repository, one descriptor per file exhausts the
// system-wide table and takes unrelated processes down with it.
func TestWatchDescriptorsDoNotGrowWithTheTree(t *testing.T) {
	watching := func(files int) int {
		root := t.TempDir()
		for i := range files {
			write(t, root, "d"+strconv.Itoa(i%50), strconv.Itoa(i))
		}
		before := openFDs(t)
		r := startWatch(t, Watch, root)
		opened := openFDs(t) - before
		r.stop()
		time.Sleep(200 * time.Millisecond) // descriptors are closed asynchronously
		return opened
	}

	small, large := watching(10), watching(3000)
	if large > small+10 {
		t.Errorf("watching 3000 files opened %d descriptors, 10 files opened %d; want about the same", large, small)
	}
}

func TestWatchFollowsHoweverTheRootIsSpelled(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "parent", "Notes")
	write(t, root, "a.md")
	if err := os.Symlink(root, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "parent"), filepath.Join(base, "linked-parent")); err != nil {
		t.Fatal(err)
	}

	spellings := map[string]string{
		"symlink":               filepath.Join(base, "link"),
		"symlinked parent":      filepath.Join(base, "linked-parent", "Notes"),
		"different letter case": filepath.Join(base, "parent", "nOTES"),
	}
	for name, spelling := range spellings {
		t.Run(name, func(t *testing.T) {
			if _, err := os.Stat(spelling); err != nil {
				t.Skipf("this volume is case-sensitive: %v", err)
			}
			r := startWatch(t, Watch, spelling)
			r.settle()
			write(t, root, ".git", "index")
			r.expectQuiet("a write under .git")
			write(t, root, "a.md")
			r.expectChange("an edit")
			r.stop()
		})
	}
}

func TestWatchFailsWhenTheRootMoves(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	write(t, root, "a.md")
	r := startWatch(t, Watch, root)
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-r.done:
		if !errors.Is(err, errRootMoved) {
			t.Errorf("watch returned %v, want errRootMoved", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch kept running after its root was moved away")
	}
}

func TestClassifyEvent(t *testing.T) {
	// Values from FSEvents.h.
	const (
		mustScanSubDirs = 0x1
		userDropped     = 0x2
		kernelDropped   = 0x4
		rootChangedFlag = 0x20
		itemModified    = 0x1000
	)
	tests := map[string]struct {
		path  string
		flags uint32
		want  eventKind
	}{
		"edit":                          {"/repo/a.md", itemModified, eventChange},
		"write under .git":              {"/repo/.git/index", itemModified, eventIgnored},
		"events lost in the tree":       {"/repo/a", mustScanSubDirs, eventChange},
		"events lost, noticed in .git":  {"/repo/.git", mustScanSubDirs, eventChange},
		"events dropped by the service": {"/", mustScanSubDirs | userDropped, eventChange},
		"events dropped by the kernel":  {"/", mustScanSubDirs | kernelDropped, eventChange},
		"root moved":                    {"/repo", rootChangedFlag, eventRootMoved},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := classifyEvent("/repo", tt.path, tt.flags); got != tt.want {
				t.Errorf("classifyEvent(%q, %#x) = %v, want %v", tt.path, tt.flags, got, tt.want)
			}
		})
	}
}
