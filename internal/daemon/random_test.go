package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/Aadil101/p4watch/internal/reconcile"
	"github.com/stretchr/testify/require"
)

// Whatever happens to the workspace, the answer the daemon ends up serving is
// identical to one computed from scratch.
//
// Where the platform reports every change, the backstop is set far beyond the
// test, so nothing can hide a wrong answer by quietly recomputing it. A failure
// prints the seed and the operations.
func TestAnswerMatchesFullPassUnderRandomChanges(t *testing.T) {
	for i := range 3 {
		seed := uint64(time.Now().UnixNano()) + uint64(i)
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomChanges(t, seed) })
	}
}

func randomChanges(t *testing.T, seed uint64) {
	churn := p4test.NewChurn(t, seed)
	mine := churn.Mine

	backstop := time.Hour
	if runtime.GOOS == "darwin" {
		// The kqueue watcher silently misses some changes under churn like this,
		// so here only the backstop can deliver the promise.
		backstop = time.Second
	}
	s := New(mine, Config{
		Backstop: backstop,
		Debounce: 20 * time.Millisecond,
		MaxWait:  100 * time.Millisecond,
		Confirm:  150 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { _, ok, _, _ := s.snapshot(); return ok }, 10*time.Second, 10*time.Millisecond)

	for batch := range 12 {
		for range 1 + batch%5 {
			churn.Step()
		}

		var got, want []reconcile.Change
		ok := false
		for deadline := time.Now().Add(5 * time.Second); !ok && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			truth, err := reconcile.Run(ctx, mine)
			require.NoError(t, err)
			res, _, lastErr, _ := s.snapshot()
			require.NoError(t, lastErr)
			got, want = res.Changes, truth.Changes
			ok = fmt.Sprint(got) == fmt.Sprint(want)
		}
		require.True(t, ok, "seed %d\nops %q\ngot  %v\nwant %v", seed, churn.Log, got, want)
	}
}

// During a sync a file reaches the disk before the server records that the
// workspace has it. sync -k reproduces that moment on demand: it moves only the
// record, so the file looks dirty and no event will ever say otherwise.
func TestConfirmClearsFileCaughtMidSync(t *testing.T) {
	srv := p4test.Start(t)
	mine, theirs := srv.Workspace(t, "mine"), srv.Workspace(t, "theirs")
	at := func(c *p4.Client) string { return filepath.Join(c.Root, "f.txt") }

	require.NoError(t, os.WriteFile(at(theirs), []byte("v1"), 0o644))
	srv.Run(t, theirs.Client, "", "add", at(theirs))
	srv.Run(t, theirs.Client, "", "submit", "-d", "one")
	srv.Run(t, mine.Client, "", "sync")
	srv.Run(t, theirs.Client, "", "edit", at(theirs))
	require.NoError(t, os.WriteFile(at(theirs), []byte("v2"), 0o644))
	srv.Run(t, theirs.Client, "", "submit", "-d", "two")

	s := New(mine, Config{Backstop: time.Hour, Debounce: 10 * time.Millisecond, Confirm: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	dirtyIs := func(n int) func() bool {
		return func() bool { r, ok, _, _ := s.snapshot(); return ok && r.Count() == n }
	}
	require.Eventually(t, dirtyIs(0), 5*time.Second, 5*time.Millisecond)

	require.NoError(t, os.Chmod(at(mine), 0o644))
	require.NoError(t, os.WriteFile(at(mine), []byte("v2"), 0o644))
	require.Eventually(t, dirtyIs(1), 5*time.Second, 5*time.Millisecond, "on disk, not yet recorded")
	srv.Run(t, mine.Client, "", "sync", "-k")
	require.Eventually(t, dirtyIs(0), 5*time.Second, 5*time.Millisecond, "the second look should clear it")
}
