package daemon

import (
	"path/filepath"
	"sync"
	"sync/atomic"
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

	dropped atomic.Int64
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
	ws.mu.Unlock()
}

// take returns the paths mentioned since the last call and forgets them. whole
// means the paths do not cover everything that may have changed. Call it before
// reading any state, so a change made during the pass is kept for the next one.
func (ws *watchState) take() (paths []string, whole bool) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	paths = make([]string, 0, len(ws.pending))
	for p := range ws.pending {
		paths = append(paths, p)
	}
	whole = ws.whole || ws.blind
	ws.pending, ws.whole = make(map[string]struct{}), false
	return paths, whole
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
