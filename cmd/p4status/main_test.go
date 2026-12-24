package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/daemon"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func reply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }
}

// Only a daemon that vouches for a clean workspace gets "ok".
func TestStates(t *testing.T) {
	for body, want := range map[string]string{
		`{"known":true,"count":0,"stale":false}`:  "p4:ok",
		`{"known":true,"count":3,"stale":false}`:  "p4:*3",
		`{"known":true,"count":3,"stale":true}`:   "p4:*3?",
		`{"known":true,"count":0,"stale":true}`:   "p4:?",
		`{"known":false,"count":0,"stale":false}`: "p4:?",
		`{"count":0}`:            "p4:?",
		`{"known":true,"count":`: "p4:?",
		``:                       "p4:?",
	} {
		assert.Equal(t, want, render(fetch(serve(t, reply(body)), 5*time.Second)), body)
	}
}

func TestErrorReplyIsUnknown(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"known":true,"count":0}`)
	})
	assert.Equal(t, "p4:?", render(fetch(url, 5*time.Second)))
}

func TestGivesUpOnAStuckDaemon(t *testing.T) {
	url := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	start := time.Now()
	assert.Equal(t, "p4:?", render(fetch(url, 100*time.Millisecond)))
	assert.Less(t, time.Since(start), 2*time.Second)
}

// The replies above are written by hand. This one comes from the daemon.
func TestAgainstTheDaemon(t *testing.T) {
	ws := p4test.Start(t).Workspace(t, "ws")
	d := daemon.New(ws, daemon.Config{Backstop: time.Second, Debounce: 10 * time.Millisecond})
	mux := http.NewServeMux()
	d.Register(mux)
	url := serve(t, mux.ServeHTTP) + "/summary"
	shows := func(want string) {
		t.Helper()
		require.Eventually(t, func() bool { return render(fetch(url, time.Second)) == want },
			10*time.Second, 10*time.Millisecond, "never showed %s", want)
	}

	shows("p4:?")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	shows("p4:ok")
	require.NoError(t, os.WriteFile(filepath.Join(ws.Root, "f.txt"), []byte("x"), 0o644))
	shows("p4:*1")
}

func build(t testing.TB) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "p4status.exe") // the suffix only matters on Windows
	out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput()
	require.NoError(t, err, "%s", out)
	return exe
}

// Windows ships PowerShell 5.1 as "powershell"; "pwsh" is the current version.
func TestPowerShellPrompt(t *testing.T) {
	var shells []string
	for _, name := range []string{"powershell", "pwsh"} {
		if path, err := exec.LookPath(name); err == nil {
			shells = append(shells, path)
		}
	}
	if len(shells) == 0 {
		require.NotEqual(t, "windows", runtime.GOOS, "Windows always has PowerShell")
		t.Skip("PowerShell not on PATH")
	}

	exe := build(t)
	url := serve(t, reply(`{"known":true,"count":3}`))
	script, err := filepath.Abs("../../shell/prompt.ps1")
	require.NoError(t, err)
	dir := t.TempDir()
	root, sub, sibling := filepath.Join(dir, "ws"), filepath.Join(dir, "ws", "sub"), filepath.Join(dir, "ws2")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.Mkdir(sibling, 0o755))

	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	load := func(exe string) string {
		return fmt.Sprintf(". %s -Root %s -Exe %s -Url %s", q(script), q(root), q(exe), q(url))
	}
	program := strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		`function global:prompt { "mine $global:LASTEXITCODE> " }`,
		load(exe),
		"Set-Location " + q(dir),
		strings.Replace(load(exe), q(root), "./ws", 1), // however the root is spelled
		"$global:LASTEXITCODE = 7",
		"foreach ($d in " + q(root) + "," + q(sub) + "," + q(sibling) + ") { Set-Location $d; prompt }",
		load(filepath.Join(dir, "missing")),
		"Set-Location " + q(root) + "; prompt",
	}, "\n")

	const amber, grey, reset = "\x1b[33m", "\x1b[90m", "\x1b[0m"
	want := []string{
		amber + "p4:*3" + reset + " mine 7> ",
		amber + "p4:*3" + reset + " mine 7> ",
		"mine 7> ",
		grey + "p4:?" + reset + " mine 7> ",
	}
	for _, shell := range shells {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			// A file, because passing this on the command line would need its own
			// layer of quoting.
			file := filepath.Join(t.TempDir(), "test.ps1")
			require.NoError(t, os.WriteFile(file, []byte(program), 0o644))
			cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", file)
			// Newer versions strip colors from redirected output; PowerShell 5.1
			// ignores this.
			cmd.Env = append(os.Environ(), "__SuppressAnsiEscapeSequences=")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			got := strings.Split(strings.TrimRight(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n"), "\n")
			assert.Equal(t, want, got)
		})
	}
}

// What a prompt pays each time it is drawn, including starting the process.
func BenchmarkPrompt(b *testing.B) {
	exe := build(b)
	srv := httptest.NewServer(reply(`{"known":true,"count":3}`))
	defer srv.Close()
	for b.Loop() {
		out, err := exec.Command(exe, "-timeout", "5s", "-url", srv.URL).Output()
		require.NoError(b, err)
		require.Equal(b, "p4:*3\n", string(out))
	}
}
