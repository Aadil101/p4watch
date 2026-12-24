package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/Aadil101/p4watch/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With this set, the test binary stands in for p4: asked about certain paths it
// fails, and asked about the whole workspace it hangs.
const fakeP4 = "P4WATCH_TEST_FAKE_P4"

// With this set to a path, the test binary passes everything on to the real p4,
// but holds back questions about the whole workspace while that path exists. It
// makes a full pass take as long as a test needs.
const slowP4 = "P4WATCH_TEST_SLOW_P4"

func TestMain(m *testing.M) {
	if os.Getenv(fakeP4) != "" {
		if !slices.Contains(os.Args, "-x") {
			time.Sleep(time.Minute)
		}
		os.Exit(1)
	}
	if hold := os.Getenv(slowP4); hold != "" {
		for !slices.Contains(os.Args, "-x") {
			if _, err := os.Stat(hold); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cmd := exec.Command("p4", os.Args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if cmd.Run() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// While a slow full pass runs, the daemon may already know of changes that the
// cached answer does not have. It must not present that answer as current.
func TestAnswerIsStaleWhileKnownChangesWaitForAFullPass(t *testing.T) {
	cases := map[string]struct {
		backstop time.Duration
		stick    time.Duration // time for a backstop pass to start and get stuck
		files    int
	}{
		"too many changes to recheck":      {backstop: time.Hour, files: maxRecheck + 200},
		"an edit during the backstop pass": {backstop: 300 * time.Millisecond, stick: time.Second, files: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := p4test.Start(t).Workspace(t, "ws")
			hold := filepath.Join(t.TempDir(), "hold")
			t.Setenv(slowP4, hold)
			exe, err := os.Executable()
			require.NoError(t, err)
			c.Bin = exe

			// Patient enough that writing all the files counts as one burst. Split in
			// two, it would be small enough to recheck, with no full pass.
			s := New(c, Config{Backstop: tc.backstop, Debounce: 500 * time.Millisecond, MaxWait: 3 * time.Second})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			answer := func(count int, stale bool) func() bool {
				return func() bool {
					b := getSummary(t, s)
					return b["known"] == true && b["count"] == float64(count) && b["stale"] == stale
				}
			}
			require.Eventually(t, answer(0, false), 10*time.Second, 10*time.Millisecond, "clean at first")

			require.NoError(t, os.WriteFile(hold, nil, 0o644))
			time.Sleep(tc.stick)
			for i := range tc.files {
				touch(t, filepath.Join(c.Root, fmt.Sprintf("f%d", i)))
			}
			require.Eventually(t, answer(0, true), 15*time.Second, 10*time.Millisecond, "still confident in an old answer")

			require.NoError(t, os.Remove(hold))
			require.Eventually(t, answer(tc.files, false), 20*time.Second, 10*time.Millisecond, "caught up")
		})
	}
}

// Once a recheck fails, the cached answer is known to be missing a change. It
// must say so at once, not after the full pass that follows, which can be slow.
func TestFailedRecheckIsStaleBeforeTheFullPassEnds(t *testing.T) {
	t.Setenv(fakeP4, "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	root := t.TempDir()
	s := New(&p4.Client{Root: root, Bin: exe}, Config{})
	s.store(reconcile.Result{At: time.Now()})
	s.needFull = false

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.refresh(ctx, []string{root}, false) }()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool { _, _, lastErr, _ := s.snapshot(); return lastErr != nil },
		10*time.Second, 10*time.Millisecond, "still confident after a failed recheck")
	select {
	case <-done:
		require.Fail(t, "the full pass was supposed to be still running")
	default:
	}
}

// The mark must not flicker on everyday edits, must not wait when events were
// lost, and must cover a change until its pass is over, not just until it starts.
func TestOverdue(t *testing.T) {
	const grace = 50 * time.Millisecond
	ws := newWatchState(t.TempDir())
	assert.False(t, ws.overdue(grace), "nothing noted")

	ws.note("f")
	assert.False(t, ws.overdue(grace), "only just noted")
	time.Sleep(2 * grace)
	assert.True(t, ws.overdue(grace), "waiting for a pass")
	ws.take()
	assert.True(t, ws.overdue(grace), "the pass is still running")
	ws.note("g")
	ws.settled()
	assert.False(t, ws.overdue(grace), "f is settled and g has only just been noted")

	ws.take()
	ws.settled()
	ws.noteLost()
	assert.True(t, ws.overdue(grace), "lost events get no grace")
	ws.take()
	assert.True(t, ws.overdue(grace), "until a pass has made up for them")
	ws.settled()
	assert.False(t, ws.overdue(grace))
}
