package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// watchBuffer holds events between reads. One buffer serves the whole tree,
	// so it is generous: a large sync has to fit in it while a batch is handled.
	watchBuffer = 1 << 20
	// networkBuffer is the most Windows accepts when the root is on a network
	// drive.
	networkBuffer = 64 << 10

	// Names and write times say what was added, removed, renamed, or edited.
	// Attributes add the read-only flag, which p4 edit and p4 submit change.
	watchFilter = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
		windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES
)

var (
	errStopped  = errors.New("watcher closed")
	errOverflow = errors.New("the event buffer overflowed")
)

// treeWatcher watches the whole workspace through one recursive
// ReadDirectoryChangesW watch on its root.
//
// A watch per directory would not do here. Each one holds its directory open, and
// Windows refuses to rename a directory while anything beneath it is open, so the
// daemon would stop its user from moving directories around. It also means there
// is nothing to add when a directory appears or moves.
//
// The price is one event buffer for the whole tree. If it overflows Windows
// discards its contents and says so, and recoverFrom asks for a full pass.
type treeWatcher struct {
	watchState
	longRoot string // root without 8.3 short names; "" if Windows cannot say

	dir   windows.Handle // the root, opened for reading changes
	ready windows.Handle // event: the outstanding read has completed
	stop  windows.Handle // event: Close was called
	reads [2]*dirRead    // one is filled by the kernel while the other is handled

	// stop and ready, in the order wait asks about them. They are kept here
	// because the x/sys wrapper passes the list on as a plain integer, which is
	// only safe for memory that cannot move, and a list local to wait would be
	// on the stack.
	waitFor [2]windows.Handle

	pin runtime.Pinner

	closing sync.Once
	done    chan struct{} // closed once the reader is gone and what it used is released
}

// dirRead is the memory behind one read. The kernel writes to it until the read
// completes, so it is pinned and released only once no read is outstanding.
type dirRead struct {
	ov  windows.Overlapped
	buf []byte
}

// newTreeWatcher starts watching everything under root. Changes made from the
// moment it returns are reported.
func newTreeWatcher(root string) (*treeWatcher, error) {
	return newTreeWatcherSize(root, watchBuffer)
}

func newTreeWatcherSize(root string, size int) (_ *treeWatcher, err error) {
	name, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return nil, err
	}
	tw := &treeWatcher{watchState: newWatchState(root), done: make(chan struct{})}
	tw.longRoot, _ = longPath(root)
	defer func() {
		if err != nil {
			tw.release()
			closeHandle(tw.stop)
		}
	}()

	tw.dir, err = windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	if tw.ready, err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		return nil, err
	}
	if tw.stop, err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		return nil, err
	}

	tw.waitFor = [2]windows.Handle{tw.stop, tw.ready}

	tw.allocate(size)
	err = tw.start(tw.reads[0])
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) && size > networkBuffer {
		tw.allocate(networkBuffer)
		err = tw.start(tw.reads[0])
	}
	if err != nil {
		return nil, fmt.Errorf("watch %s: %w", root, err)
	}
	log.Printf("watching %s recursively with a %d KB buffer", root, len(tw.reads[0].buf)>>10)
	go tw.read()
	return tw, nil
}

// allocate replaces the read buffers. No read may be outstanding.
func (tw *treeWatcher) allocate(size int) {
	tw.pin.Unpin()
	for i := range tw.reads {
		r := &dirRead{buf: make([]byte, size)}
		tw.pin.Pin(r)
		tw.pin.Pin(&r.buf[0])
		tw.reads[i] = r
	}
}

// start asks for the next batch of events, to be written to r. At most one read
// is outstanding at a time. Between reads Windows collects events itself.
func (tw *treeWatcher) start(r *dirRead) error {
	r.ov = windows.Overlapped{HEvent: tw.ready}
	return windows.ReadDirectoryChanges(tw.dir, &r.buf[0], uint32(len(r.buf)), true, watchFilter, nil, &r.ov, 0)
}

// wait blocks until the read into r completes and returns how many bytes it
// wrote. However it returns, the kernel is finished with r.
func (tw *treeWatcher) wait(r *dirRead) (n uint32, err error) {
	const readDone = windows.WAIT_OBJECT_0 + 1
	which, err := windows.WaitForMultipleObjects(tw.waitFor[:], false, windows.INFINITE)
	if which == readDone && err == nil {
		err = windows.GetOverlappedResult(tw.dir, &r.ov, &n, false)
		return n, err
	}
	if err == nil {
		err = errStopped
	}
	// Cancelling only asks. The read is over when its result can be collected.
	_ = windows.CancelIoEx(tw.dir, &r.ov)
	_ = windows.GetOverlappedResult(tw.dir, &r.ov, &n, true)
	return 0, err
}

// read hands batches of events to handle until the watcher is closed or the
// watch dies.
func (tw *treeWatcher) read() {
	defer close(tw.done)
	defer tw.release()
	current, next := tw.reads[0], tw.reads[1]
	for {
		n, err := tw.wait(current)
		switch {
		case errors.Is(err, errStopped):
			return
		case errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR):
			n = 0 // another way of saying that events were lost
		case err != nil:
			tw.fail(err)
			return
		}

		// Ask for more before handling what came, to leave the kernel's own
		// buffer as little to hold as possible.
		startErr := tw.start(next)
		if n == 0 {
			// A completed read with nothing in it means there was too much.
			tw.recoverFrom(errOverflow)
		} else {
			tw.handle(current.buf[:n])
		}
		if startErr != nil {
			tw.fail(startErr)
			return
		}
		current, next = next, current
	}
}

// handle notes the path of every event in a batch.
func (tw *treeWatcher) handle(batch []byte) {
	for {
		ev := (*windows.FileNotifyInformation)(unsafe.Pointer(&batch[0]))
		tw.event(ev.Action, windows.UTF16ToString(unsafe.Slice(&ev.FileName, ev.FileNameLength/2)))
		if ev.NextEntryOffset == 0 {
			return
		}
		batch = batch[ev.NextEntryOffset:]
	}
}

// event notes one event. name is relative to the root. A rename arrives as two
// events, one for each name.
func (tw *treeWatcher) event(action uint32, name string) {
	name, ok := tw.longName(name)
	if !ok {
		tw.noteWhole()
		tw.signal(tw.pokes)
		return
	}
	if inMetadataDir(name) {
		return
	}
	path := filepath.Join(tw.root, name)
	// Storms repeat themselves, so look at the disk only for paths that are news.
	if !tw.mentioned(path) {
		if action == windows.FILE_ACTION_MODIFIED {
			if info, err := os.Lstat(path); err == nil && info.IsDir() {
				// A directory's own timestamp or attributes changed. Whatever
				// caused it has an event of its own, and noting it here would
				// recheck everything beneath it for nothing.
				return
			}
		}
		tw.note(path)
	}
	tw.signal(tw.pokes)
}

// mentioned reports whether the next take already covers path. It is asked after
// the change was made, so the pass that follows that take will see the change.
func (tw *treeWatcher) mentioned(path string) bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	_, ok := tw.pending[path]
	return ok || tw.whole
}

// inMetadataDir reports whether name is inside a Perforce metadata directory,
// which the workspace walk leaves out. name itself does not count: it may be a
// plain file, and rechecking a metadata directory finds nothing.
func inMetadataDir(name string) bool {
	parts := strings.Split(name, string(filepath.Separator))
	for _, dir := range parts[:len(parts)-1] {
		if strings.HasPrefix(dir, ".p4") {
			return true
		}
	}
	return false
}

// longName undoes 8.3 short names (PROGRA~1). An event can carry one if the
// program that made the change used it, and it would match nothing in the
// answer. It fails if the name might be short and nothing by that name is left
// to ask about.
func (tw *treeWatcher) longName(name string) (string, bool) {
	if !maybeShort(name) {
		return name, true
	}
	long, err := longPath(filepath.Join(tw.root, name))
	if err != nil || tw.longRoot == "" {
		return "", false
	}
	rel, err := filepath.Rel(tw.longRoot, long)
	return rel, err == nil
}

// maybeShort reports whether name has the "~1" that every short name has.
func maybeShort(name string) bool {
	for i := 1; i < len(name); i++ {
		if name[i-1] == '~' && name[i] >= '0' && name[i] <= '9' {
			return true
		}
	}
	return false
}

func longPath(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", err
	}
	if int(n) > len(buf) {
		return "", windows.ERROR_INSUFFICIENT_BUFFER
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// recoverFrom handles a hole in the event stream: we may not get a poke for a
// real change, so force a full re-anchor rather than trust the stream. The watch
// itself carries on.
func (tw *treeWatcher) recoverFrom(err error) {
	tw.dropped.Add(1)
	tw.noteLost()
	log.Printf("dropped events, forcing re-anchor: %v", err)
	tw.signal(tw.force)
}

// fail handles the end of the watch, for example because the root was deleted.
// Nothing will be mentioned from here on, so only full passes can be trusted: one
// now, and then the backstop's.
func (tw *treeWatcher) fail(err error) {
	tw.mu.Lock()
	tw.blind = true
	tw.mu.Unlock()
	tw.noteLost()
	log.Printf("stopped watching %s (%v); from now on only the backstop refreshes the answer", tw.root, err)
	tw.signal(tw.force)
}

// run returns when ctx is cancelled or the watch has ended. Events are read from
// the moment the watcher is created, so there is nothing to start.
func (tw *treeWatcher) run(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-tw.done:
	}
}

// release frees what reading needs. No read may be outstanding. The stop event is
// not included: Close may still use it after the watch has died.
func (tw *treeWatcher) release() {
	closeHandle(tw.dir)
	closeHandle(tw.ready)
	tw.pin.Unpin()
}

func closeHandle(h windows.Handle) {
	if h != 0 && h != windows.InvalidHandle {
		_ = windows.CloseHandle(h)
	}
}

// Close stops the watch and returns once the reader is gone.
func (tw *treeWatcher) Close() error {
	tw.closing.Do(func() {
		_ = windows.SetEvent(tw.stop)
		<-tw.done
		closeHandle(tw.stop)
	})
	return nil
}
