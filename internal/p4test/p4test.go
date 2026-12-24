// Package p4test runs disposable Perforce servers for tests.
package p4test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/stretchr/testify/require"
)

// Server is a disposable Perforce server. These tests exist because the
// question "which revision is the workspace compared against?" is answered by
// p4 itself, so a hand-built depot map cannot catch getting it wrong.
type Server struct {
	port string
	dir  string
}

// Start runs a throwaway p4d on a loopback port, skipping the test when the
// Perforce binaries are not installed. The server is case-sensitive, as Linux
// servers are, because that is the stricter one to send paths to.
func Start(t *testing.T) *Server {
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
		out, err := exec.Command(p4d, "-C0", "-r", root, "-cset "+set).CombinedOutput()
		require.NoError(t, err, "p4d -cset %s: %s", set, out)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().String()
	require.NoError(t, l.Close())

	srv := exec.Command(p4d, "-C0", "-r", root, "-p", port, "-L", filepath.Join(dir, "log"))
	require.NoError(t, srv.Start())
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()
	})

	s := &Server{port: port, dir: dir}
	require.NoError(t, os.Mkdir(s.tmp(), 0o755))
	require.Eventually(t, func() bool {
		return s.command("-p", port, "-u", "tester", "info").Run() == nil
	}, 10*time.Second, 50*time.Millisecond, "p4d did not come up")

	// Some server versions create a user on first use, but not for passwd itself,
	// so run something else first. Recent servers then refuse a user without a
	// password whatever security says.
	_ = s.command("-p", port, "-u", "tester", "configure", "show").Run()
	const pw = "Throwaway-9x7\n"
	s.Run(t, "", pw+pw, "passwd")
	s.Run(t, "", pw, "login")
	return s
}

// command prepares one p4 command with its own temporary folder, so that it
// cannot upset p4 commands running elsewhere, or be upset by them. The daemon's
// own commands do the same; see p4.Client.
func (s *Server) command(args ...string) *exec.Cmd {
	cmd := exec.Command("p4", args...)
	cmd.Env = append(os.Environ(), "TMP="+s.tmp(), "TEMP="+s.tmp())
	return cmd
}

func (s *Server) tmp() string { return filepath.Join(s.dir, "tmp") }

// Run executes one p4 command and fails the test if it errors.
func (s *Server) Run(t *testing.T, client, stdin string, args ...string) string {
	t.Helper()
	global := []string{"-p", s.port, "-u", "tester"}
	if client != "" {
		global = append(global, "-c", client)
	}
	cmd := s.command(append(global, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "p4 %v: %s", args, out)
	return string(out)
}

// Workspace creates a client whose root is a fresh directory.
func (s *Server) Workspace(t *testing.T, name string) *p4.Client {
	t.Helper()
	return s.WorkspaceWithLineEnd(t, name, "local")
}

// WorkspaceWithLineEnd is Workspace with a chosen LineEnd setting.
func (s *Server) WorkspaceWithLineEnd(t *testing.T, name, lineEnd string) *p4.Client {
	t.Helper()
	root := filepath.Join(s.dir, name)
	require.NoError(t, os.Mkdir(root, 0o755))
	spec := fmt.Sprintf("Client: %s\nOwner: tester\nRoot: %s\nLineEnd: %s\nView:\n\t//depot/... //%s/...\n", name, root, lineEnd, name)
	s.Run(t, "", spec, "client", "-i")
	return &p4.Client{Port: s.port, User: "tester", Client: name, Root: root}
}

// Try executes one p4 command and ignores failure, for tests that throw
// operations at a workspace without caring which ones apply.
func (s *Server) Try(client string, args ...string) {
	_ = s.command(append([]string{"-p", s.port, "-u", "tester", "-c", client}, args...)...).Run()
}
