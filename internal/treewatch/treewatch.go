// Package treewatch tells a caller that something in a repository's working
// tree changed. It hides how each platform finds that out, and it leaves out
// everything under a .git directory, so that a daemon committing in response
// to a change does not wake itself up.
//
// Every platform provides the same entry point:
//
//	func Watch(ctx context.Context, root string, h Handler) error
//
// Watch covers root and everything below it, including directories created
// later, until ctx is canceled, and then returns nil. Its resources are
// released by then, except that the system may take a moment longer to close
// descriptors. Any other return is an error meaning the tree is no longer
// watched; calling Watch again is the way to recover.
package treewatch

import (
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
)

// Handler receives what Watch reports. Its functions must not block, because
// they run on the watch's own delivery path.
type Handler struct {
	// Ready is called once, when changes from here on will be reported.
	Ready func()
	// Changed is called after anything outside .git changed. It is also
	// called when the platform reports that it lost events, since a change may
	// have been among them, and it may be called for a change made shortly
	// before Ready.
	Changed func()
	Logger  *slog.Logger
}

var errRootMoved = errors.New("the watched directory was moved, replaced, or deleted")

// insideGitDir reports whether path is a .git entry or lies under one, at any
// depth below root. The part of path above root doesn't count.
func insideGitDir(root, path string) bool {
	below := strings.TrimPrefix(path, root)
	return slices.Contains(strings.Split(below, string(filepath.Separator)), ".git")
}
