package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/require"
)

// Changing an ignore file changes the verdict on files that no event mentions.
func TestIgnoreFileAppliesAtOnce(t *testing.T) {
	c := p4test.Start(t).Workspace(t, "ws")
	touch(t, filepath.Join(c.Root, "a.log"))
	touch(t, filepath.Join(c.Root, "b.log"))

	s := New(c, Config{Backstop: time.Hour, Debounce: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	count := func(n int) func() bool {
		return func() bool { r, ok, _, _ := s.snapshot(); return ok && r.Count() == n }
	}
	require.Eventually(t, count(2), 10*time.Second, 10*time.Millisecond, "both logs")

	ignore := filepath.Join(c.Root, ".p4ignore")
	require.NoError(t, os.WriteFile(ignore, []byte("*.log\n"), 0o644))
	require.Eventually(t, count(1), 10*time.Second, 10*time.Millisecond, "only the ignore file")

	require.NoError(t, os.Remove(ignore))
	require.Eventually(t, count(2), 10*time.Second, 10*time.Millisecond, "both logs again")
}
