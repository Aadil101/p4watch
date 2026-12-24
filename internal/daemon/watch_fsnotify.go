//go:build !windows

package daemon

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
)

// treeWatcher is the watcher for platforms other than Windows, which has its own
// in watch_windows.go. fsnotify is not recursive, so every directory gets its own
// watch; directories created later are watched as their Create event arrives.
type treeWatcher struct {
	watchState
	w       *fsnotify.Watcher
	watched map[string]struct{} // directories that have a watch; guarded by mu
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
		watchState: newWatchState(root),
		w:          w,
		watched:    make(map[string]struct{}),
	}
	if err := tw.addTree(root); err != nil {
		w.Close()
		return nil, err
	}
	log.Printf("watching %d dirs under %s", len(tw.watched), root)
	return tw, nil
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
			tw.handle(ev)
		case err, ok := <-tw.w.Errors:
			if !ok {
				return
			}
			tw.recoverFrom(err)
		}
	}
}

// handle turns one raw event into the paths to recheck and a poke.
func (tw *treeWatcher) handle(ev fsnotify.Event) {
	if !filepath.IsAbs(ev.Name) {
		// The kqueue backend can deliver an event for a watch it has
		// already forgotten, with no path. If that was a removal, it goes
		// on to report ".", which is the daemon's own working directory
		// and not part of the workspace. Something changed and we cannot
		// say where, so only a full pass covers it.
		tw.noteWhole()
		tw.signal(tw.pokes)
		return
	}
	info, err := os.Lstat(ev.Name)
	isDir := err == nil && info.IsDir()
	if isDir && !ev.Has(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) {
		// A directory's own timestamp or mode changed. Whatever caused
		// it is reported by the directory's watch, and noting it here
		// would recheck everything beneath it for nothing.
		return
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
}

// recoverFrom handles a hole in the event stream: events were dropped, so we may
// not get a poke for a real change. Force a full re-anchor rather than trust the stream.
// One of the lost events may have been a new directory, so first look for any
// that are missing a watch.
func (tw *treeWatcher) recoverFrom(err error) {
	tw.dropped.Add(1)
	// The lost events may also have been moves, so start from the library's own
	// list of watches.
	watched := make(map[string]struct{})
	for _, dir := range tw.w.WatchList() {
		watched[dir] = struct{}{}
	}
	tw.mu.Lock()
	tw.watched = watched
	tw.mu.Unlock()
	_ = tw.addTree(tw.root)
	tw.noteLost()
	log.Printf("fsnotify dropped events, forcing re-anchor: %v", err)
	tw.signal(tw.force)
}

func (tw *treeWatcher) Close() error { return tw.w.Close() }
