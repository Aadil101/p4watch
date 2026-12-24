package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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

			assertWatched(t, tw, deep)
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

	assertNotWatched(t, tw, meta)
	touch(t, filepath.Join(meta, "db"))
	assert.False(t, poked(tw, quiet), "change inside a metadata directory")
	paths, whole := tw.take()
	assert.NotContains(t, paths, filepath.Join(meta, "db"))
	assert.False(t, whole)
}

func TestWatcherTake(t *testing.T) {
	root := t.TempDir()
	tw := startWatcher(t, root)

	file := filepath.Join(root, "f.txt")
	touch(t, file)
	require.True(t, poked(tw, 2*time.Second))
	settle(tw)
	paths, whole := tw.take()
	assert.Equal(t, []string{file}, paths)
	assert.False(t, whole)

	paths, whole = tw.take()
	assert.Empty(t, paths, "taken paths are forgotten")
	assert.False(t, whole)

	for i := range maxRecheck + 1 {
		tw.note(filepath.Join(root, strconv.Itoa(i)))
	}
	_, whole = tw.take()
	assert.True(t, whole, "too many paths to be worth listing")
	_, whole = tw.take()
	assert.False(t, whole)

	tw.blind = true
	_, whole = tw.take()
	assert.True(t, whole, "an unwatchable directory makes every pass a full one")
}

// A name can be reused after the directory that had it moves away, and the watch
// that followed the old directory must not pass for one on the new directory.
func TestWatcherCoversReusedDirectoryName(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "d", "a", "b")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	tw := startWatcher(t, root)

	require.NoError(t, os.Rename(filepath.Join(root, "d"), filepath.Join(root, "moved")))
	settle(tw)
	require.NoError(t, os.MkdirAll(deep, 0o755))
	settle(tw)

	touch(t, filepath.Join(deep, "new.txt"))
	assert.True(t, poked(tw, 2*time.Second), "change in the new directory")
}

// Watching must not get in the way of the person using the workspace. Windows
// refuses to rename a directory while anything beneath it is held open.
func TestWatcherAllowsDirectoryRenames(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "p", "a", "b", "c"), 0o755))
	tw := startWatcher(t, root)

	was, is := filepath.Join(root, "p", "a"), filepath.Join(root, "p", "a2")
	require.NoError(t, os.Rename(was, is))
	settle(tw)
	paths, _ := tw.take()
	assert.Contains(t, paths, was)
	assert.Contains(t, paths, is)

	deep := filepath.Join(is, "b", "c", "new.txt")
	touch(t, deep)
	require.True(t, poked(tw, 2*time.Second), "change deep inside the renamed directory")
	settle(tw)
	paths, _ = tw.take()
	assert.Contains(t, paths, deep)
}
