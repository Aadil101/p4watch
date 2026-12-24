package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// One recursive watch covers every directory, so there is no list to check here.
// The shared tests check what matters: whether a change is noticed.
func assertWatched(*testing.T, *treeWatcher, string)    {}
func assertNotWatched(*testing.T, *treeWatcher, string) {}

func forced(tw *treeWatcher) bool {
	select {
	case <-tw.force:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// Overflows the real buffer: the reader is stalled while more changes are made
// than a small buffer can hold.
func TestWatcherRecoversFromOverflow(t *testing.T) {
	root := t.TempDir()
	tw, err := newTreeWatcherSize(root, 4096)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tw.Close() })

	tw.mu.Lock() // the reader needs this to note a path
	for i := range 500 {
		touch(t, filepath.Join(root, fmt.Sprintf("file-with-a-longer-name-%d.txt", i)))
	}
	tw.mu.Unlock()

	require.True(t, forced(tw), "no forced pass after dropped events")
	settle(tw)
	_, whole := tw.take()
	assert.True(t, whole)
	assert.Positive(t, tw.dropped.Load())

	after := filepath.Join(root, "after.txt")
	touch(t, after)
	require.True(t, poked(tw, 2*time.Second), "the watch must survive an overflow")
	settle(tw)
	paths, whole := tw.take()
	assert.Equal(t, []string{after}, paths)
	assert.False(t, whole)
}

// Once the root is gone nothing will ever be mentioned again, and the daemon has
// to be told rather than left believing that all is quiet.
func TestWatcherReportsItsOwnDeath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	require.NoError(t, os.Mkdir(root, 0o755))
	tw := startWatcher(t, root)

	require.NoError(t, os.Remove(root))
	require.True(t, forced(tw), "no forced pass after the watch died")
	for range 2 {
		_, whole := tw.take()
		assert.True(t, whole, "every pass from here on is a full one")
	}
	select {
	case <-tw.done:
	case <-time.After(2 * time.Second):
		assert.Fail(t, "the reader is still running")
	}
	assert.NoError(t, tw.Close())
}

func TestWatcherNeedsARoot(t *testing.T) {
	_, err := newTreeWatcher(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)

	file := filepath.Join(t.TempDir(), "file")
	touch(t, file)
	_, err = newTreeWatcher(file)
	assert.Error(t, err)
}

// Closing cancels a read the kernel may be writing at that moment.
func TestWatcherClosesUnderLoad(t *testing.T) {
	root := t.TempDir()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(filepath.Join(root, fmt.Sprint(i%50)), []byte("x"), 0o644)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()

	for range 100 {
		tw, err := newTreeWatcher(root)
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, tw.Close(), "closing twice is harmless")
	}
}

// p4 edit and p4 submit flip this flag, sometimes without touching the contents.
func TestWatcherSeesReadOnlyFlag(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "f.txt")
	touch(t, file)
	tw := startWatcher(t, root)

	for _, mode := range []os.FileMode{0o444, 0o644} {
		require.NoError(t, os.Chmod(file, mode))
		require.True(t, poked(tw, 2*time.Second), "mode %o", mode)
		settle(tw)
		paths, _ := tw.take()
		assert.Equal(t, []string{file}, paths)
	}
}

func TestInMetadataDir(t *testing.T) {
	for name, want := range map[string]bool{
		`.p4tmp\db`:       true,
		`a\.p4tmp\b\db`:   true,
		`.p4ignore`:       false, // a file: the walk includes it
		`a\.p4ignore`:     false,
		`a\x.p4\f`:        false,
		`plain\file.txt`:  false,
		`.p4tmp`:          false,
		`.p4config\a\b\c`: true,
	} {
		assert.Equal(t, want, inMetadataDir(name), name)
	}
}

func TestWatcherExpandsShortNames(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a long directory name")
	require.NoError(t, os.Mkdir(dir, 0o755))
	long, err := windows.UTF16PtrFromString(dir)
	require.NoError(t, err)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	require.NoError(t, err)
	short := filepath.Base(windows.UTF16ToString(buf[:n]))
	if short == filepath.Base(dir) {
		t.Skip("this volume does not create short names")
	}
	tw := startWatcher(t, root)

	touch(t, filepath.Join(root, short, "f.txt"))
	require.True(t, poked(tw, 2*time.Second))
	settle(tw)
	paths, whole := tw.take()
	assert.Equal(t, []string{filepath.Join(dir, "f.txt")}, paths)
	assert.False(t, whole)

	// With nothing left to ask, the name could be short for anything.
	tw.event(windows.FILE_ACTION_REMOVED, `GONE~1.TXT`)
	_, whole = tw.take()
	assert.True(t, whole)
}
