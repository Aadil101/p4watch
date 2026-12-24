package daemon

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/fsnotify/fsnotify"
)

// treeWatcher watches a workspace tree for changes and turns them into two
// signals the daemon acts on:
//
//   - pokes: an ordinary change happened. The daemon coalesces these and, after
//     a debounce, collects the paths with take. A path only says WHERE to look,
//     never what happened there: what is on disk when the path is rechecked
//     decides the answer.
//   - force: something happened that means we may have MISSED changes (fsnotify
//     reported a buffer overflow / dropped events). We cannot trust that a poke
//     will arrive for whatever we lost, so we demand an immediate re-anchor to
//     close the window instead of waiting for the debounce or the backstop.
//
// fsnotify is not recursive on any platform, so every directory gets its own
// watch; directories created later are watched as their Create event arrives.
// On Windows each watch owns a ReadDirectoryChangesW buffer, so a very large
// tree is memory-heavy: dropping to a single bWatchSubtree watch is possible
// later, but per-directory watches are what the benchmark proved out.
type treeWatcher struct {
	w     *fsnotify.Watcher
	root  string
	pokes chan struct{}
	force chan struct{}

	mu      sync.Mutex
	pending map[string]struct{} // paths mentioned since the last take
	whole   bool                // paths alone are not enough: check everything
	blind   bool                // some directory has no watch, so whole stays set
	watched map[string]struct{} // directories that have a watch

	dropped atomic.Int64
}

// newTreeWatcher creates a watcher and adds a watch for every directory under
// root (skipping Perforce metadata dirs, which would only generate self-noise).
// The startup walk is a cold-start cost, not on any query path.
func newTreeWatcher(root string) (*treeWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	tw := &treeWatcher{
		w:    w,
		root: root,
		// Buffered depth 1: the channels carry "there is work", not a count. A
		// pending signal already means "re-anchor", so extra ones coalesce away.
		pokes:   make(chan struct{}, 1),
		force:   make(chan struct{}, 1),
		pending: make(map[string]struct{}),
		watched: make(map[string]struct{}),
	}
	if err := tw.addTree(root); err != nil {
		w.Close()
		return nil, err
	}
	log.Printf("watching %d dirs under %s", len(tw.watched), root)
	return tw, nil
}

// note records that something happened at path. Past maxRecheck paths the list
// stops being worth keeping, because a full pass is cheaper than rechecking it.
func (tw *treeWatcher) note(path string) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.whole {
		return
	}
	tw.pending[path] = struct{}{}
	if path == filepath.Clean(tw.root) || len(tw.pending) > maxRecheck {
		tw.whole = true
	}
}

func (tw *treeWatcher) noteWhole() {
	tw.mu.Lock()
	tw.whole = true
	tw.mu.Unlock()
}

// take returns the paths mentioned since the last call and forgets them. whole
// means the paths do not cover everything that may have changed. Call it before
// reading any state, so a change made during the pass is kept for the next one.
func (tw *treeWatcher) take() (paths []string, whole bool) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	paths = make([]string, 0, len(tw.pending))
	for p := range tw.pending {
		paths = append(paths, p)
	}
	whole = tw.whole || tw.blind
	tw.pending, tw.whole = make(map[string]struct{}), false
	return paths, whole
}

// rewatch makes the watches at and beneath path match what is there now, after
// something appeared at, vanished from, or moved away from it.
//
// Old watches are dropped first because a watch can follow a directory that has
// been moved while keeping its old name. Left in place, it would make a new
// directory of that name look watched when it is not.
func (tw *treeWatcher) rewatch(path string) {
	tw.mu.Lock()
	var old []string
	if _, wasDir := tw.watched[path]; wasDir {
		beneath := path + string(filepath.Separator)
		for dir := range tw.watched {
			if dir == path || strings.HasPrefix(dir, beneath) {
				old = append(old, dir)
				delete(tw.watched, dir)
			}
		}
	}
	tw.mu.Unlock()
	for _, dir := range old {
		_ = tw.w.Remove(dir) // often gone already, which is what we want
	}
	_ = tw.addTree(path)
}

// addTree adds a watch for root and every directory beneath it, leaving out
// directories that already have one.
func (tw *treeWatcher) addTree(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip it, don't abort the walk
		}
		if !d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".p4") {
			return filepath.SkipDir
		}
		tw.mu.Lock()
		_, ok := tw.watched[path]
		tw.mu.Unlock()
		if !ok {
			tw.addDir(path)
		}
		return nil
	})
}

func (tw *treeWatcher) addDir(path string) {
	if err := tw.w.Add(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return // already gone again; its removal is an event of its own
		}
		// Changes in this directory will never be mentioned, so from here on
		// only full passes can be trusted to see everything.
		tw.mu.Lock()
		first := !tw.blind
		tw.blind = true
		tw.mu.Unlock()
		if first {
			log.Printf("cannot watch %s (%v); every re-anchor will be a full pass", path, err)
		}
		return
	}
	tw.mu.Lock()
	tw.watched[path] = struct{}{}
	tw.mu.Unlock()
}

// run consumes fsnotify's channels until ctx is cancelled or the watcher closes,
// translating raw events into pokes and drops into forced re-anchors.
func (tw *treeWatcher) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-tw.w.Events:
			if !ok {
				return
			}
			info, err := os.Lstat(ev.Name)
			isDir := err == nil && info.IsDir()
			if isDir && !ev.Has(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) {
				// A directory's own timestamp or mode changed. Whatever caused
				// it is reported by the directory's watch, and noting it here
				// would recheck everything beneath it for nothing.
				continue
			}
			if ev.Has(fsnotify.Create | fsnotify.Remove | fsnotify.Rename) {
				// A directory can arrive with contents already in it (moved in,
				// or created faster than we react), and only its top level
				// produces an event, so this covers everything beneath it. The
				// walk adds each watch before listing that directory, so a child
				// is either listed or produces its own event. For a plain file
				// there is nothing to watch.
				tw.rewatch(ev.Name)
			}
			tw.note(ev.Name)
			tw.signal(tw.pokes)
		case err, ok := <-tw.w.Errors:
			if !ok {
				return
			}
			tw.recoverFrom(err)
		}
	}
}

// recoverFrom handles a hole in the event stream. On Windows this is
// ReadDirectoryChangesW buffer overflow: events were dropped, so we may not get a
// poke for a real change. Force a full re-anchor rather than trust the stream.
// One of the lost events may have been a new directory, so first look for any
// that are missing a watch.
func (tw *treeWatcher) recoverFrom(err error) {
	tw.dropped.Add(1)
	// The lost events may also have been moves, so start from the library's own
	// list of watches: on Windows it renames them as directories move.
	watched := make(map[string]struct{})
	for _, dir := range tw.w.WatchList() {
		watched[dir] = struct{}{}
	}
	tw.mu.Lock()
	tw.watched = watched
	tw.mu.Unlock()
	_ = tw.addTree(tw.root)
	tw.noteWhole()
	log.Printf("fsnotify dropped events, forcing re-anchor: %v", err)
	tw.signal(tw.force)
}

// signal does a non-blocking send: if a signal is already pending, this one
// coalesces into it. The receiver re-anchors once regardless of how many events
// piled up, which is exactly the collapsing we want.
func (tw *treeWatcher) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (tw *treeWatcher) Close() error { return tw.w.Close() }
