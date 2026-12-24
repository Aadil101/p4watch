package reconcile

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// p4Server is a disposable Perforce server. These tests exist because the
// question "which revision is the workspace compared against?" is answered by
// p4 itself, so a hand-built depot map cannot catch getting it wrong.
type p4Server struct {
	port string
	dir  string
}

// startP4 runs a throwaway p4d on a loopback port, skipping the test when the
// Perforce binaries are not installed.
func startP4(t *testing.T) *p4Server {
	t.Helper()
	p4d, err := exec.LookPath("p4d")
	if err != nil {
		t.Skip("p4d not on PATH")
	}
	if _, err := exec.LookPath("p4"); err != nil {
		t.Skip("p4 not on PATH")
	}

	dir := t.TempDir()
	// Keep the developer's own Perforce settings and tickets out of the test,
	// and the test's out of theirs.
	t.Setenv("P4CONFIG", "")
	t.Setenv("P4PASSWD", "")
	t.Setenv("P4ENVIRO", filepath.Join(dir, "enviro"))
	t.Setenv("P4TICKETS", filepath.Join(dir, "tickets"))
	t.Setenv("P4TRUST", filepath.Join(dir, "trust"))

	root := filepath.Join(dir, "server")
	require.NoError(t, os.Mkdir(root, 0o755))
	for _, set := range []string{"security=0", "dm.user.noautocreate=0"} {
		out, err := exec.Command(p4d, "-r", root, "-cset "+set).CombinedOutput()
		require.NoError(t, err, "p4d -cset %s: %s", set, out)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().String()
	require.NoError(t, l.Close())

	srv := exec.Command(p4d, "-r", root, "-p", port, "-L", filepath.Join(dir, "log"))
	require.NoError(t, srv.Start())
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()
	})

	s := &p4Server{port: port, dir: dir}
	require.Eventually(t, func() bool {
		return exec.Command("p4", "-p", port, "-u", "tester", "info").Run() == nil
	}, 10*time.Second, 50*time.Millisecond, "p4d did not come up")

	// Recent servers refuse a user without a password whatever security says.
	const pw = "Throwaway-9x7\n"
	s.run(t, "", pw+pw, "passwd")
	s.run(t, "", pw, "login")
	return s
}

// run executes one p4 command and fails the test if it errors.
func (s *p4Server) run(t *testing.T, client, stdin string, args ...string) string {
	t.Helper()
	global := []string{"-p", s.port, "-u", "tester"}
	if client != "" {
		global = append(global, "-c", client)
	}
	cmd := exec.Command("p4", append(global, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "p4 %v: %s", args, out)
	return string(out)
}

// workspace creates a client whose root is a fresh directory.
func (s *p4Server) workspace(t *testing.T, name string) *p4.Client {
	t.Helper()
	root := filepath.Join(s.dir, name)
	require.NoError(t, os.Mkdir(root, 0o755))
	spec := fmt.Sprintf("Client: %s\nOwner: tester\nRoot: %s\nView:\n\t//depot/... //%s/...\n", name, root, name)
	s.run(t, "", spec, "client", "-i")
	return &p4.Client{Port: s.port, User: "tester", Client: name, Root: root}
}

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
	s := startP4(t)
	mine, theirs := s.workspace(t, "mine"), s.workspace(t, "theirs")

	for _, name := range []string{"same.txt", "edited.txt", "removed.txt", "both.txt"} {
		p := filepath.Join(theirs.Root, name)
		writeFile(t, p, "v1 of "+name)
		s.run(t, theirs.Client, "", "add", p)
	}
	s.run(t, theirs.Client, "", "submit", "-d", "first")
	s.run(t, mine.Client, "", "sync")
	require.Empty(t, dirty(t, mine), "freshly synced workspace")

	for _, name := range []string{"edited.txt", "both.txt"} {
		p := filepath.Join(theirs.Root, name)
		s.run(t, theirs.Client, "", "edit", p)
		writeFile(t, p, "v2, a different length, of "+name)
	}
	s.run(t, theirs.Client, "", "delete", filepath.Join(theirs.Root, "removed.txt"))
	added := filepath.Join(theirs.Root, "added.txt")
	writeFile(t, added, "new at head")
	s.run(t, theirs.Client, "", "add", added)
	s.run(t, theirs.Client, "", "submit", "-d", "second")

	assert.Empty(t, dirty(t, mine), "someone else's submit is not a local change")

	// Matching head by hand is still a local change against what was synced.
	both := filepath.Join(mine.Root, "both.txt")
	require.NoError(t, os.Chmod(both, 0o644))
	writeFile(t, both, "v2, a different length, of both.txt")
	assert.Equal(t, map[string]string{"both.txt": "edit"}, dirty(t, mine))

	writeFile(t, both, "v1 of both.txt")
	require.NoError(t, os.Chmod(both, 0o444)) // sync refuses to clobber a writable file
	s.run(t, mine.Client, "", "sync")
	assert.Empty(t, dirty(t, mine), "after syncing to head")
}

// A workspace that has synced nothing has an empty baseline. That is a real
// answer, not a failed pass: files on disk are adds, and depot files the
// workspace never asked for are not deletes.
func TestRunNeverSyncedWorkspace(t *testing.T) {
	s := startP4(t)
	mine, theirs := s.workspace(t, "mine"), s.workspace(t, "theirs")

	assert.Empty(t, dirty(t, mine), "empty depot")

	p := filepath.Join(theirs.Root, "depot.txt")
	writeFile(t, p, "in the depot")
	s.run(t, theirs.Client, "", "add", p)
	s.run(t, theirs.Client, "", "submit", "-d", "first")
	assert.Empty(t, dirty(t, mine), "nothing synced")

	writeFile(t, filepath.Join(mine.Root, "local.txt"), "never added")
	assert.Equal(t, map[string]string{"local.txt": "add"}, dirty(t, mine))
}
