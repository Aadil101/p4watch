//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertWatched(t *testing.T, tw *treeWatcher, dir string) {
	t.Helper()
	assert.Contains(t, tw.w.WatchList(), dir)
}

func assertNotWatched(t *testing.T, tw *treeWatcher, dir string) {
	t.Helper()
	assert.NotContains(t, tw.w.WatchList(), dir)
}

// Losing events can mean losing the news that a directory exists, so recovery
// has to find it and watch it as well as asking for a full pass.
func TestWatcherRecoversFromDroppedEvents(t *testing.T) {
	root := t.TempDir()
	lost := filepath.Join(root, "lost")
	require.NoError(t, os.Mkdir(lost, 0o755))
	tw := startWatcher(t, root)
	require.NoError(t, tw.w.Remove(lost)) // as if its Create event never came

	tw.recoverFrom(fsnotify.ErrEventOverflow)
	select {
	case <-tw.force:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "no forced pass after dropped events")
	}
	_, whole := tw.take()
	assert.True(t, whole)
	assert.Contains(t, tw.w.WatchList(), lost)
}

// An event that does not say where it happened must lead to a full pass. It must
// not add a path to recheck, or a watch on the daemon's own working directory.
func TestWatcherChecksEverythingAfterEventWithoutPath(t *testing.T) {
	for name, ev := range map[string]fsnotify.Event{
		"empty": {Op: fsnotify.Remove},
		"dot":   {Name: ".", Op: fsnotify.Create},
	} {
		t.Run(name, func(t *testing.T) {
			tw := startWatcher(t, t.TempDir())
			settle(tw)
			tw.take()

			tw.handle(ev)
			require.True(t, poked(tw, 2*time.Second))
			paths, whole := tw.take()
			assert.True(t, whole)
			assert.Empty(t, paths)
			assertNotWatched(t, tw, ".")
		})
	}
}
