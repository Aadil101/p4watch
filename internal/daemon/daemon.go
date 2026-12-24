// Package daemon is the p4watch daemon core: the cached view of the workspace,
// the loop that keeps it fresh, and the HTTP endpoints that serve it. The
// command in cmd/p4watchd is a thin wrapper that parses flags and starts a
// Server; everything with behavior lives here so it can be tested without a
// process or a socket.
//
// The design rule that makes this honest: the daemon never reports a confident
// "clean" that its latest check did not back up. Until a first pass succeeds,
// the answer is "unknown". If a later pass or recheck fails, the last good
// answer is kept but marked "stale" until one succeeds. It is also marked stale
// while a change the daemon knows about has waited too long to be checked, as
// happens during a slow full pass. A caller (like a shell prompt) must render
// both differently from clean. A cheap wrong "all clear" is the one failure this
// tool exists to avoid.
//
// Freshness comes from two sources. Filesystem events (see treeWatcher) say
// which paths to recheck, so the answer tracks edits within a debounce window at
// a cost proportional to the edits. A periodic backstop pass over the whole
// workspace runs regardless, so a change that produced no event can never keep
// the answer wrong for longer than the backstop interval. Events shrink the
// staleness window; the backstop, not the events, is the correctness guarantee.
package daemon

import (
	"context"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/reconcile"
)

// Default loop timings. Debounce and MaxWait shape how event bursts coalesce;
// Backstop is the safety-net re-anchor interval that bounds staleness even if
// events fail entirely.
const (
	defaultBackstop = 2 * time.Minute
	defaultDebounce = 500 * time.Millisecond
	defaultMaxWait  = 2 * time.Second
	defaultConfirm  = 2 * time.Second
)

// maxRecheck is the most paths a recheck will take on. Asking the server about
// paths one by one overtakes the cost of asking about a whole 100k-file
// workspace at a few thousand paths; this stays clear of that point.
const maxRecheck = 1000

// recheckTimeout is far more than a recheck needs. The answer looks current until
// the recheck ends, so a server that hangs must not hold it there for long.
const recheckTimeout = 30 * time.Second

// staleAfter is how much longer than MaxWait a known change may wait before the
// answer is marked stale. An ordinary recheck is done well within it, so everyday
// edits do not make the mark flicker.
const staleAfter = time.Second

// Config tunes the re-anchor loop. Zero fields take the package defaults.
type Config struct {
	Backstop time.Duration // periodic re-anchor; the missed-event safety net
	Debounce time.Duration // quiet window after an event before re-anchoring
	MaxWait  time.Duration // cap so sustained churn still re-anchors this often
	Confirm  time.Duration // how long after finding a file dirty to look again
}

func (c Config) withDefaults() Config {
	if c.Backstop <= 0 {
		c.Backstop = defaultBackstop
	}
	if c.Debounce <= 0 {
		c.Debounce = defaultDebounce
	}
	if c.MaxWait <= 0 {
		c.MaxWait = defaultMaxWait
	}
	if c.Confirm <= 0 {
		c.Confirm = defaultConfirm
	}
	return c
}

// Server is the daemon's cached view of the workspace plus the connection it
// reconciles against. The cached fields are guarded for concurrent reads (the
// endpoints) against the single writer (the re-anchor loop). client and cfg are
// set once at construction and never mutated, so they need no lock.
type Server struct {
	client   *p4.Client
	backstop time.Duration
	debounce time.Duration
	maxWait  time.Duration
	confirm  time.Duration

	needFull bool // the last pass failed or none has run; only the loop uses this

	mu       sync.RWMutex
	result   reconcile.Result
	ok       bool        // has any reconcile pass ever succeeded?
	lastErr  error       // error from the most recent pass, if it failed
	anchored time.Time   // when the cached result was produced
	watch    *watchState // what the watcher has seen; nil if there is no watcher
}

// New builds a Server that reconciles c, using cfg (with defaults applied).
func New(c *p4.Client, cfg Config) *Server {
	cfg = cfg.withDefaults()
	return &Server{
		client:   c,
		backstop: cfg.Backstop,
		debounce: cfg.Debounce,
		maxWait:  cfg.MaxWait,
		confirm:  cfg.Confirm,
		needFull: true,
	}
}

func (s *Server) store(r reconcile.Result) {
	s.mu.Lock()
	s.result, s.ok, s.lastErr, s.anchored = r, true, nil, r.At
	s.mu.Unlock()
}

func (s *Server) fail(err error) {
	s.mu.Lock()
	s.lastErr = err
	// Note: we keep the last good result and ok flag. A single failed poll
	// doesn't erase what we last knew; it just ages. Callers see age + error.
	s.mu.Unlock()
}

// snapshot returns a consistent copy of the fields the endpoints report.
func (s *Server) snapshot() (r reconcile.Result, ok bool, lastErr error, age time.Duration) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	age = time.Duration(0)
	if !s.anchored.IsZero() {
		age = time.Since(s.anchored)
	}
	return s.result, s.ok, s.lastErr, age
}

// overdue reports whether the answer has been missing a known change for too
// long. Ask before taking a snapshot: the other way around, a pass that ends in
// between would make the older answer look current.
func (s *Server) overdue() bool {
	s.mu.RLock()
	ws := s.watch
	s.mu.RUnlock()
	return ws != nil && ws.overdue(s.maxWait+staleAfter)
}

// Run keeps the cached answer fresh until ctx is cancelled. It starts a file
// watcher and drives re-anchoring from its signals; if the watcher cannot start,
// it degrades to backstop-only polling rather than failing, since a slower-to-
// refresh answer is still correct.
func (s *Server) Run(ctx context.Context) {
	tw, err := newTreeWatcher(s.client.Root)
	if err != nil {
		log.Printf("file watching unavailable (%v); backstop polling only", err)
		s.loop(ctx, nil, nil, passes{full: func() { s.anchor(ctx) }})
		return
	}
	defer tw.Close()
	s.mu.Lock()
	s.watch = &tw.watchState
	s.mu.Unlock()
	go tw.run(ctx)

	// Files to look at again. Each waits in fresh until the next confirm pass and
	// is looked at in the one after, so it always gets at least the full delay,
	// and constant activity elsewhere cannot postpone it forever.
	fresh, due := map[string]struct{}{}, map[string]struct{}{}
	s.loop(ctx, tw.pokes, tw.force, passes{
		full: func() { s.anchor(ctx) },
		events: func() bool {
			paths, whole := tw.take()
			defer tw.settled()
			whole = whole || changesIgnoreRules(paths)
			for _, p := range s.refresh(ctx, paths, whole) {
				fresh[p] = struct{}{}
			}
			return len(fresh) > 0
		},
		confirm: func() bool {
			paths := slices.Collect(maps.Keys(due))
			fresh, due = map[string]struct{}{}, fresh
			s.refresh(ctx, paths, false)
			return len(due) > 0
		},
	})
}

// changesIgnoreRules reports whether any of the paths looks like an ignore file.
// Its rules decide about other files, which no event will mention.
func changesIgnoreRules(paths []string) bool {
	return slices.ContainsFunc(paths, func(p string) bool {
		return strings.Contains(strings.ToLower(filepath.Base(p)), "p4ignore")
	})
}

// passes are the actions loop schedules. They are injected so the loop's timing
// can be tested without a live Perforce server.
type passes struct {
	full    func()      // check the whole workspace
	events  func() bool // handle what the watcher saw; true asks for a confirm
	confirm func() bool // look again at what was in doubt; true asks for another
}

// loop drives re-anchoring from three sources until ctx is done:
//   - pokes: coalesced filesystem-change signals, re-anchored after a debounce
//     (capped by maxWait so sustained churn still refreshes)
//   - force: signals that demand an immediate re-anchor (e.g. dropped events)
//   - the backstop ticker: runs even with no events, bounding staleness
//
// It also runs confirm passes, a fixed delay after one is asked for.
func (s *Server) loop(ctx context.Context, pokes, force <-chan struct{}, p passes) {
	p.full() // one pass now: we want a real answer before we start serving

	backstop := time.NewTicker(s.backstop)
	defer backstop.Stop()

	var (
		timer         *time.Timer
		debounceC     <-chan time.Time
		burstDeadline time.Time // latest we will let a burst delay a re-anchor
		confirmC      <-chan time.Time
	)
	events := func() {
		if p.events() && confirmC == nil {
			confirmC = time.After(s.confirm)
		}
	}
	stopDebounce := func() {
		if timer != nil {
			timer.Stop()
		}
		debounceC = nil
		burstDeadline = time.Time{}
	}

	for {
		select {
		case <-ctx.Done():
			stopDebounce()
			return

		case <-pokes:
			// Debounce: wait for the edits to settle, but never past the burst
			// deadline, so a stream that never goes quiet still re-anchors.
			if debounceC == nil {
				burstDeadline = time.Now().Add(s.maxWait)
			}
			wait := s.debounce
			if d := time.Until(burstDeadline); d < wait {
				wait = d
			}
			if wait < 0 {
				wait = 0
			}
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(wait)
			}
			debounceC = timer.C

		case <-debounceC:
			stopDebounce()
			events()

		case <-force:
			stopDebounce()
			events()

		case <-confirmC:
			confirmC = nil
			if p.confirm() {
				confirmC = time.After(s.confirm)
			}

		case <-backstop.C:
			p.full()
			// Count from the end of the pass. Were a pass to outlast the
			// interval, the next would always be due, and waiting edits would
			// have to win a coin toss to be looked at.
			backstop.Reset(s.backstop)
		}
	}
}

// anchor performs one full reconcile pass and records the result honestly: a
// failure keeps the last good answer and surfaces the error, it never fabricates
// a clean state. Each pass is bounded so a hung server can't wedge the loop.
func (s *Server) anchor(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	r, err := reconcile.Run(ctx, s.client)
	s.needFull = err != nil
	if err != nil {
		s.fail(err)
		log.Printf("reconcile failed: %v", err)
		return
	}
	s.store(r)
	log.Printf("reconciled: %d dirty (%d walked, %d hashed, %d depot) in %s",
		r.Count(), r.Walked, r.Hashed, r.DepotFiles, r.Took.Round(time.Millisecond))
}

// refresh brings the answer up to date for the given paths, or for the whole
// workspace when whole is set, when there are too many paths, or when the
// current answer is not one that can be built on.
//
// It returns the paths worth looking at once more shortly afterwards. During a
// sync a new file reaches the disk before the server records that the workspace
// has it, so a file can look dirty for a moment with no later event to correct
// it. A real change is still dirty on the second look.
func (s *Server) refresh(parent context.Context, paths []string, whole bool) (doubtful []string) {
	prev, _, _, _ := s.snapshot()
	if whole || s.needFull || len(paths) > maxRecheck {
		s.anchor(parent)
		before := make(map[string]struct{}, len(prev.Changes))
		for _, ch := range prev.Changes {
			before[ch.Path] = struct{}{}
		}
		return s.dirtyNow(func(path string) bool {
			_, was := before[path]
			return !was
		})
	}
	if len(paths) == 0 {
		return nil
	}
	// Look again at what is already dirty too. A submit or sync can settle such
	// a file by changing only the server's record, which no event reports.
	mentioned := reconcile.Under(paths)
	if len(paths)+len(prev.Changes) <= maxRecheck {
		for _, ch := range prev.Changes {
			if !mentioned(ch.Path) {
				paths = append(paths, ch.Path)
			}
		}
	}

	ctx, cancel := context.WithTimeout(parent, recheckTimeout)
	defer cancel()
	r, err := reconcile.Recheck(ctx, s.client, prev, paths)
	if err != nil {
		// The paths have already been taken, so nothing short of a full pass
		// would revisit them. Until it succeeds, the answer is missing a change.
		s.fail(err)
		log.Printf("recheck failed, running a full pass: %v", err)
		s.anchor(parent)
		return nil
	}
	s.store(r)
	log.Printf("rechecked %d paths: %d dirty (%d walked, %d hashed) in %s",
		len(paths), r.Count(), r.Walked, r.Hashed, r.Took.Round(time.Millisecond))
	return s.dirtyNow(mentioned)
}

// dirtyNow lists the files in the current answer that keep accepts.
func (s *Server) dirtyNow(keep func(path string) bool) []string {
	cur, _, _, _ := s.snapshot()
	var out []string
	for _, ch := range cur.Changes {
		if keep(ch.Path) {
			out = append(out, ch.Path)
		}
	}
	return out
}
