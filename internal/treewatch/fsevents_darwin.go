package treewatch

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <stdint.h>
#include <stdlib.h>

extern void treewatchDeliver(uintptr_t handle, size_t count, char **paths, FSEventStreamEventFlags *flags);

static void treewatch_on_events(ConstFSEventStreamRef stream, void *info, size_t count, void *paths,
                                const FSEventStreamEventFlags *flags, const FSEventStreamEventId *ids) {
	treewatchDeliver((uintptr_t)info, count, (char **)paths, (FSEventStreamEventFlags *)flags);
}

static FSEventStreamRef treewatch_create(const char *root, uintptr_t handle, double latency) {
	CFStringRef path = CFStringCreateWithFileSystemRepresentation(NULL, root);
	if (path == NULL) {
		return NULL;
	}
	CFArrayRef paths = CFArrayCreate(NULL, (const void **)&path, 1, &kCFTypeArrayCallBacks);
	CFRelease(path);
	if (paths == NULL) {
		return NULL;
	}
	FSEventStreamContext context = {0, (void *)handle, NULL, NULL, NULL};
	FSEventStreamRef stream = FSEventStreamCreate(NULL, treewatch_on_events, &context, paths,
		kFSEventStreamEventIdSinceNow, latency,
		kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer | kFSEventStreamCreateFlagWatchRoot);
	CFRelease(paths);
	return stream;
}

static void treewatch_noop(void *unused) {}

// Invalidating stops new callbacks from being queued, and the empty
// synchronous block then waits out one that was already running, so the handle
// is unused once this returns.
static void treewatch_release(FSEventStreamRef stream, dispatch_queue_t queue) {
	FSEventStreamInvalidate(stream);
	dispatch_sync_f(queue, NULL, treewatch_noop);
	FSEventStreamRelease(stream);
	dispatch_release(queue);
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"runtime/cgo"
	"time"
	"unsafe"
)

// eventLatency is how long FSEvents may hold an event back to deliver it
// together with the ones after it. The caller debounces over seconds, so this
// only has to be long enough to batch a burst.
const eventLatency = 10 * time.Millisecond

const (
	// lostEvents covers every way FSEvents says it could not report events one
	// by one.
	lostEvents = uint32(C.kFSEventStreamEventFlagMustScanSubDirs |
		C.kFSEventStreamEventFlagUserDropped |
		C.kFSEventStreamEventFlagKernelDropped)
	rootChanged = uint32(C.kFSEventStreamEventFlagRootChanged)
)

var errRootMoved = errors.New("the watched directory was moved, replaced, or deleted")

// Watch reports changes below root. See the package documentation for its
// contract.
//
// It uses one FSEvents stream, which the system keeps for the tree as a whole:
// the descriptors it costs depend on how deep root is, not on what it holds.
func Watch(ctx context.Context, root string, h Handler) error {
	root, err := realPath(root)
	if err != nil {
		return err
	}

	s := &stream{root: root, changed: h.Changed, rootMoved: make(chan struct{}, 1)}
	handle := cgo.NewHandle(s)
	defer handle.Delete()

	cRoot := C.CString(root)
	defer C.free(unsafe.Pointer(cRoot))
	ref := C.treewatch_create(cRoot, C.uintptr_t(handle), C.double(eventLatency.Seconds()))
	if ref == nil {
		return fmt.Errorf("watching %s: could not create an FSEvents stream", root)
	}
	queue := C.dispatch_queue_create(nil, nil)
	C.FSEventStreamSetDispatchQueue(ref, queue)
	defer C.treewatch_release(ref, queue)

	if C.FSEventStreamStart(ref) == 0 {
		return fmt.Errorf("watching %s: could not start the FSEvents stream", root)
	}
	defer C.FSEventStreamStop(ref)
	h.Ready()

	select {
	case <-ctx.Done():
		return nil
	case <-s.rootMoved:
		return fmt.Errorf("watching %s: %w", root, errRootMoved)
	}
}

// realPath resolves path the way FSEvents spells it when reporting events:
// symlinks followed, and letter case as stored on disk. filepath.EvalSymlinks
// keeps the caller's letter case.
func realPath(path string) (string, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	resolved, err := C.realpath(cPath, nil)
	if resolved == nil {
		return "", fmt.Errorf("resolving %s: %w", path, err)
	}
	defer C.free(unsafe.Pointer(resolved))
	return C.GoString(resolved), nil
}

// stream is the Go side of one running FSEvents stream.
type stream struct {
	root      string
	changed   func()
	rootMoved chan struct{}
}

type eventKind int

const (
	eventIgnored eventKind = iota
	eventChange
	eventRootMoved
)

func classifyEvent(root, path string, flags uint32) eventKind {
	switch {
	case flags&rootChanged != 0:
		return eventRootMoved
	case flags&lostEvents != 0:
		// The path only says where the loss was noticed, so it can't be used
		// to rule the working tree out.
		return eventChange
	case insideGitDir(root, path):
		return eventIgnored
	default:
		return eventChange
	}
}

//export treewatchDeliver
func treewatchDeliver(handle C.uintptr_t, count C.size_t, paths **C.char, flags *C.FSEventStreamEventFlags) {
	s := cgo.Handle(handle).Value().(*stream)
	eventPaths := unsafe.Slice(paths, int(count))
	eventFlags := unsafe.Slice(flags, int(count))

	changed := false
	for i := range eventPaths {
		switch classifyEvent(s.root, C.GoString(eventPaths[i]), uint32(eventFlags[i])) {
		case eventChange:
			changed = true
		case eventRootMoved:
			select {
			case s.rootMoved <- struct{}{}:
			default:
			}
		}
	}
	if changed {
		s.changed()
	}
}
