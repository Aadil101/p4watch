package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quiet is how long the watcher must stay silent before a test treats earlier
// activity as fully delivered.
const quiet = 200 * time.Millisecond

func startWatcher(t *testing.T, root string) *treeWatcher {
	t.Helper()
	tw, err := newTreeWatcher(root)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = tw.Close()
	})
	go tw.run(ctx)
	return tw
}

// settle drains pokes until none arrive for the quiet window, so the next poke
// can only come from what the test does next.
func settle(tw *treeWatcher) {
	for poked(tw, quiet) {
	}
}

func poked(tw *treeWatcher, within time.Duration) bool {
	select {
	case <-tw.pokes:
		return true
	case <-time.After(within):
		return false
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
}

// A directory can appear with contents already in it, and only its top level
// produces a Create event. Everything beneath it must be watched as well, or
// later changes down there go unnoticed until the backstop.
func TestWatcherCoversNewDirectoryTrees(t *testing.T) {
	cases := map[string]func(t *testing.T, root string) (deep string){
		"moved in from outside": func(t *testing.T, root string) string {
			src := filepath.Join(t.TempDir(), "tree")
			require.NoError(t, os.MkdirAll(filepath.Join(src, "a", "b"), 0o755))
			touch(t, filepath.Join(src, "a", "b", "old.txt"))
			require.NoError(t, os.Rename(src, filepath.Join(root, "tree")))
			return filepath.Join(root, "tree", "a", "b")
		},
		"created all at once": func(t *testing.T, root string) string {
			deep := filepath.Join(root, "x", "y", "z")
			require.NoError(t, os.MkdirAll(deep, 0o755))
			return deep
		},
		"moved within the workspace": func(t *testing.T, root string) string {
			require.NoError(t, os.Rename(filepath.Join(root, "before"), filepath.Join(root, "after")))
			return filepath.Join(root, "after", "a", "b")
		},
	}
	for name, arrive := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "before", "a", "b"), 0o755))
			tw := startWatcher(t, root)

			deep := arrive(t, root)
			require.True(t, poked(tw, 2*time.Second), "the new directory itself")
			settle(tw)

			assert.Contains(t, tw.w.WatchList(), deep)
			touch(t, filepath.Join(deep, "new.txt"))
			assert.True(t, poked(tw, 2*time.Second), "change deep inside the new tree")
		})
	}
}

// Perforce metadata directories are skipped at startup, and must stay skipped
// when they appear later.
func TestWatcherSkipsNewMetadataDirs(t *testing.T) {
	root := t.TempDir()
	tw := startWatcher(t, root)

	meta := filepath.Join(root, ".p4tmp")
	require.NoError(t, os.Mkdir(meta, 0o755))
	require.True(t, poked(tw, 2*time.Second))
	settle(tw)

	assert.NotContains(t, tw.w.WatchList(), meta)
}
