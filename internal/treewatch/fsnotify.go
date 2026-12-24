package treewatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

// watchFSNotify implements Watch with one fsnotify watch per directory.
//
// It builds on macOS, where the tests hold it to the same contract as the
// native watch, but must not be used there: fsnotify's kqueue backend opens a
// descriptor for every file in every watched directory.
func watchFSNotify(ctx context.Context, root string, h Handler) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("creating watcher: %w", err)
	}
	defer watcher.Close()

	if err := addRecursive(watcher, root); err != nil {
		return fmt.Errorf("watching %s: %w", root, err)
	}
	h.Ready()

	for {
		select {
		case <-ctx.Done():
			return nil

		case event, ok := <-watcher.Events:
			if !ok {
				return errors.New("watcher events channel closed unexpectedly")
			}
			if event.Name == root && (event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename)) {
				return fmt.Errorf("watching %s: %w", root, errRootMoved)
			}
			if insideGitDir(root, event.Name) {
				continue
			}
			if event.Has(fsnotify.Create) {
				if info, statErr := os.Stat(event.Name); statErr == nil && info.IsDir() {
					if err := addRecursive(watcher, event.Name); err != nil {
						h.Logger.Warn("failed to watch new directory", "path", event.Name, "error", err)
					}
				}
			}
			h.Changed()

		case err, ok := <-watcher.Errors:
			if !ok {
				return errors.New("watcher errors channel closed unexpectedly")
			}
			h.Logger.Warn("watcher error", "error", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				h.Changed()
			}
		}
	}
}

// addRecursive adds watches for root and every subdirectory except .git.
func addRecursive(w *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" {
			return filepath.SkipDir
		}
		return w.Add(path)
	})
}
