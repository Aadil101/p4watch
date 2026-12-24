package daemon

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/reconcile"
	"github.com/stretchr/testify/require"
)

// With this set, the test binary stands in for p4: asked about certain paths it
// fails, and asked about the whole workspace it hangs.
const fakeP4 = "P4WATCH_TEST_FAKE_P4"

func TestMain(m *testing.M) {
	if os.Getenv(fakeP4) != "" {
		if !slices.Contains(os.Args, "-x") {
			time.Sleep(time.Minute)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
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
