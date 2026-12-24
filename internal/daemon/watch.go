package daemon

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// watchState is the half of a treeWatcher that is the same on every platform.
// Each platform's treeWatcher embeds it and feeds it filesystem events, which it
// turns into two signals the daemon acts on:
//
//   - pokes: an ordinary change happened. The daemon coalesces these and, after
//     a debounce, collects the paths with take. A path only says WHERE to look,
//     never what happened there: what is on disk when the path is rechecked
//     decides the answer.
//   - force: something happened that means we may have MISSED changes (dropped
//     events, or a watch that died). We cannot trust that a poke will arrive for
//     whatever we lost, so we demand an immediate re-anchor to close the window
//     instead of waiting for the debounce or the backstop.
type watchState struct {
	root  string
	pokes chan struct{}
	force chan struct{}

	mu      sync.Mutex
	pending map[string]struct{} // paths mentioned since the last take
	whole   bool                // paths alone are not enough: check everything
	blind   bool                // some changes will never be mentioned, so whole stays set
	waiting backlog             // changes since the last take
	taken   backlog             // changes that the pass now running will settle

	dropped atomic.Int64
}

// backlog describes changes that the cached answer does not have yet.
type backlog struct {
	since time.Time // when the first one was noted; zero if there are none
	lost  bool      // events were dropped, so there is no telling what is missing
}

func (b *backlog) add() {
	if b.since.IsZero() {
		b.since = time.Now()
	}
}

func (b backlog) overdue(grace time.Duration) bool {
	return b.lost || (!b.since.IsZero() && time.Since(b.since) > grace)
}

func newWatchState(root string) watchState {
	return watchState{
		root: root,
		// Buffered depth 1: the channels carry "there is work", not a count. A
		// pending signal already means "re-anchor", so extra ones coalesce away.
		pokes:   make(chan struct{}, 1),
		force:   make(chan struct{}, 1),
		pending: make(map[string]struct{}),
	}
}

// note records that something happened at path. Past maxRecheck paths the list
// stops being worth keeping, because a full pass is cheaper than rechecking it.
func (ws *watchState) note(path string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.waiting.add()
	if ws.whole {
		return
	}
	ws.pending[path] = struct{}{}
	if path == filepath.Clean(ws.root) || len(ws.pending) > maxRecheck {
		ws.whole = true
	}
}

func (ws *watchState) noteWhole() {
	ws.mu.Lock()
	ws.whole = true
	ws.waiting.add()
	ws.mu.Unlock()
}

// noteLost records that events were dropped, or that no more will come.
func (ws *watchState) noteLost() {
	ws.mu.Lock()
	ws.whole = true
	ws.waiting.lost = true
	ws.mu.Unlock()
}

// take returns the paths mentioned since the last call and forgets them. whole
// means the paths do not cover everything that may have changed. Call it before
// reading any state, so a change made during the pass is kept for the next one,
// and call settled once the pass is over.
func (ws *watchState) take() (paths []string, whole bool) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	paths = make([]string, 0, len(ws.pending))
	for p := range ws.pending {
		paths = append(paths, p)
	}
	whole = ws.whole || ws.blind
	ws.pending, ws.whole = make(map[string]struct{}), false
	ws.taken, ws.waiting = ws.waiting, backlog{}
	return paths, whole
}

// settled says that the pass for the last take is over. Either its result is in
// the answer now, or the answer has been marked as failed.
func (ws *watchState) settled() {
	ws.mu.Lock()
	ws.taken = backlog{}
	ws.mu.Unlock()
}

// overdue reports whether the answer has been missing a known change for longer
// than grace, or events were lost and no pass has made up for it yet.
func (ws *watchState) overdue(grace time.Duration) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.waiting.overdue(grace) || ws.taken.overdue(grace)
}

// signal does a non-blocking send: if a signal is already pending, this one
// coalesces into it. The receiver re-anchors once regardless of how many events
// piled up, which is exactly the collapsing we want.
func (ws *watchState) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
