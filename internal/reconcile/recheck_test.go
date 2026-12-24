package reconcile

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/require"
)

// The property Recheck stands on: given every path that changed, updating the
// previous answer produces exactly what a full pass would.
//
// The changed paths come from comparing the tree before and after, which stands
// in for a watcher that never misses anything. That keeps this about Recheck
// alone, with no timing in it. A failure prints the seed and the operations.
func TestRecheckMatchesFullPassUnderRandomChanges(t *testing.T) {
	for i := range 4 {
		seed := uint64(time.Now().UnixNano()) + uint64(i)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			ctx := context.Background()
			churn := p4test.NewChurn(t, seed)
			answer, err := Run(ctx, churn.Mine)
			require.NoError(t, err)

			for batch := range 20 {
				var paths []string
				for range 1 + batch%4 {
					// Compare around every step: a file can come and go within
					// a batch and still leave a mark on what is synced.
					before := snapshotTree(churn.Mine.Root)
					churn.Step()
					paths = append(paths, changedPaths(before, snapshotTree(churn.Mine.Root))...)
				}
				for _, ch := range answer.Changes { // as the daemon does
					paths = append(paths, ch.Path)
				}

				prev := fmt.Sprint(answer.Changes)
				next, err := Recheck(ctx, churn.Mine, answer, paths)
				require.NoError(t, err)
				require.Equal(t, prev, fmt.Sprint(answer.Changes), "the previous answer is still being served")

				truth, err := Run(ctx, churn.Mine)
				require.NoError(t, err)
				require.Equal(t, truth.Changes, next.Changes, "seed %d\nops %q\npaths %q", seed, churn.Log, paths)
				answer = next
			}
		})
	}
}

func snapshotTree(root string) map[string]fs.FileInfo {
	m := make(map[string]fs.FileInfo)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && path != root {
			if info, err := d.Info(); err == nil {
				m[path] = info
			}
		}
		return nil
	})
	return m
}

func changedPaths(before, after map[string]fs.FileInfo) []string {
	var paths []string
	for p, a := range after {
		b, was := before[p]
		if !was || !os.SameFile(a, b) || a.Mode() != b.Mode() || (!a.IsDir() && !a.ModTime().Equal(b.ModTime())) {
			paths = append(paths, p)
		}
	}
	for p := range before {
		if _, is := after[p]; !is {
			paths = append(paths, p)
		}
	}
	return paths
}

// Not being allowed to look is not the same as finding nothing there. Dropping
// the file from the dirty set would be a false "clean".
func TestRecheckRefusesToGuess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs directory permissions to be enforced")
	}
	c := p4test.Start(t).Workspace(t, "ws")
	dir := filepath.Join(c.Root, "locked")
	file := filepath.Join(dir, "f.txt")
	writeFile(t, file, "added")
	prev, err := Run(context.Background(), c)
	require.NoError(t, err)
	require.Equal(t, 1, prev.Count())

	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err = Recheck(context.Background(), c, prev, []string{file})
	require.Error(t, err)
}
