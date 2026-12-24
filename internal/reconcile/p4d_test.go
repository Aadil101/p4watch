package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dirty runs a real pass and returns the dirty set keyed by lowercase base name.
func dirty(t *testing.T, c *p4.Client) map[string]string {
	t.Helper()
	res, err := Run(context.Background(), c)
	require.NoError(t, err)
	got := make(map[string]string, len(res.Changes))
	for _, ch := range res.Changes {
		got[strings.ToLower(filepath.Base(ch.Path))] = ch.Kind.String()
	}
	return got
}

// Another user's submit changes the head revision, not this workspace. Until
// the workspace syncs, none of it is a local change, and a local change to a
// file that has moved on at head must still be reported.
func TestRunComparesAgainstSyncedRevision(t *testing.T) {
	s := p4test.Start(t)
	mine, theirs := s.Workspace(t, "mine"), s.Workspace(t, "theirs")

	for _, name := range []string{"same.txt", "edited.txt", "removed.txt", "both.txt"} {
		p := filepath.Join(theirs.Root, name)
		writeFile(t, p, "v1 of "+name)
		s.Run(t, theirs.Client, "", "add", p)
	}
	s.Run(t, theirs.Client, "", "submit", "-d", "first")
	s.Run(t, mine.Client, "", "sync")
	require.Empty(t, dirty(t, mine), "freshly synced workspace")

	for _, name := range []string{"edited.txt", "both.txt"} {
		p := filepath.Join(theirs.Root, name)
		s.Run(t, theirs.Client, "", "edit", p)
		writeFile(t, p, "v2, a different length, of "+name)
	}
	s.Run(t, theirs.Client, "", "delete", filepath.Join(theirs.Root, "removed.txt"))
	added := filepath.Join(theirs.Root, "added.txt")
	writeFile(t, added, "new at head")
	s.Run(t, theirs.Client, "", "add", added)
	s.Run(t, theirs.Client, "", "submit", "-d", "second")

	assert.Empty(t, dirty(t, mine), "someone else's submit is not a local change")

	// Matching head by hand is still a local change against what was synced.
	both := filepath.Join(mine.Root, "both.txt")
	require.NoError(t, os.Chmod(both, 0o644))
	writeFile(t, both, "v2, a different length, of both.txt")
	assert.Equal(t, map[string]string{"both.txt": "edit"}, dirty(t, mine))

	writeFile(t, both, "v1 of both.txt")
	require.NoError(t, os.Chmod(both, 0o444)) // sync refuses to clobber a writable file
	s.Run(t, mine.Client, "", "sync")
	assert.Empty(t, dirty(t, mine), "after syncing to head")
}

// A workspace that has synced nothing has an empty baseline. That is a real
// answer, not a failed pass: files on disk are adds, and depot files the
// workspace never asked for are not deletes.
func TestRunNeverSyncedWorkspace(t *testing.T) {
	s := p4test.Start(t)
	mine, theirs := s.Workspace(t, "mine"), s.Workspace(t, "theirs")

	assert.Empty(t, dirty(t, mine), "empty depot")

	p := filepath.Join(theirs.Root, "depot.txt")
	writeFile(t, p, "in the depot")
	s.Run(t, theirs.Client, "", "add", p)
	s.Run(t, theirs.Client, "", "submit", "-d", "first")
	assert.Empty(t, dirty(t, mine), "nothing synced")

	writeFile(t, filepath.Join(mine.Root, "local.txt"), "never added")
	assert.Equal(t, map[string]string{"local.txt": "add"}, dirty(t, mine))
}
