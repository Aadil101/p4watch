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
		t.Fatal("no forced pass after dropped events")
	}
	_, whole := tw.take()
	assert.True(t, whole)
	assert.Contains(t, tw.w.WatchList(), lost)
}
