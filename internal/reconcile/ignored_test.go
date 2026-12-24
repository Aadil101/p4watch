package reconcile

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Files that are ignored or outside the view are not changes, and nothing else
// may go missing with them: hiding a real change is the worse mistake.
func TestIgnoredAndUnmappedFilesAreLeftOut(t *testing.T) {
	s := p4test.Start(t)
	c := s.Workspace(t, "ws")
	s.Run(t, "ws", "Client: ws\nOwner: tester\nRoot: "+c.Root+"\nView:\n"+
		"\t//depot/... //ws/...\n\t-//depot/unmapped/... //ws/unmapped/...\n\t-//depot/....tmp //ws/....tmp\n",
		"client", "-i")
	at := func(name string) string { return filepath.Join(c.Root, filepath.FromSlash(name)) }

	writeFile(t, at("src/a.c"), "synced\n")
	writeFile(t, at("src/synced.log"), "synced before it was ignored\n")
	s.Run(t, "ws", "", "add", at("src/a.c"), at("src/synced.log"))
	s.Run(t, "ws", "", "submit", "-d", "first")

	writeFile(t, at(".p4ignore"), "build/\n*.log\n!keep.log\n")
	writeFile(t, at("sub/.p4ignore"), "*.o\n")
	want := map[string]string{".p4ignore": "add"} // both of them; the keys are base names
	for name, isChange := range map[string]bool{
		"src/new.c": true, "src/x.o": true, "keep.log": true, "new/tree/deep.c": true, "near.c": true,
		"src/b.log": false, "src/build/out.c": false, "build/deep/er/out2.c": false,
		"sub/deep/y.o": false, "unmapped/u.c": false, "z.tmp": false, "new/tree/n.log": false,
	} {
		writeFile(t, at(name), "x\n")
		if isChange {
			want[filepath.Base(name)] = "add"
		}
	}
	require.NoError(t, os.Chmod(at("src/synced.log"), 0o644))
	writeFile(t, at("src/synced.log"), "ignored, but Perforce has it\n")
	want["synced.log"] = "edit"
	if os.Symlink("src", at("dirlink")) == nil { // Windows may not allow it
		require.NoError(t, os.Symlink("src", at("dirlink.log")))
		want["dirlink"] = "add"
	}

	assert.Equal(t, want, dirty(t, c))
	assert.Equal(t, want, p4Dirty(t, s, c), "p4 reconcile")

	// p4 reconcile passes over what is already opened, and names it cannot take
	// without -f. All of these are changes.
	odd := []string{"odd/w@1#%.c", "src/w@1#%.c", "a@b/%40.c"}
	if runtime.GOOS != "windows" {
		odd = append(odd, "src/st*r.c")
	}
	for _, name := range odd {
		writeFile(t, at(name), "x\n")
		want[filepath.Base(name)] = "add"
	}
	writeFile(t, at("src/opened.c"), "x\n")
	writeFile(t, at("src/forced.log"), "x\n")
	s.Run(t, "ws", "", "add", at("src/opened.c"))
	s.Run(t, "ws", "", "add", "-I", at("src/forced.log"))
	want["opened.c"], want["forced.log"] = "add", "add"
	assert.Equal(t, want, dirty(t, c), "opened files and odd names")

	// However the paths reach a recheck, it must agree with the full pass.
	ctx := context.Background()
	full, err := Run(ctx, c)
	require.NoError(t, err)
	var files []string
	require.NoError(t, filepath.WalkDir(c.Root, func(path string, d fs.DirEntry, err error) error {
		if !d.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	top, err := filepath.Glob(filepath.Join(c.Root, "*"))
	require.NoError(t, err)
	top = append(top, at(".p4ignore"))
	for name, paths := range map[string][]string{"files": files, "top level": top} {
		got, err := Recheck(ctx, c, Result{lineEnd: full.lineEnd}, paths)
		require.NoError(t, err)
		assert.Equal(t, full.Changes, got.Changes, "recheck by %s", name)
	}
	for _, f := range files {
		got, err := Recheck(ctx, c, full, []string{f})
		require.NoError(t, err)
		require.Equal(t, full.Changes, got.Changes, "recheck of %s alone", f)
	}
}

// Other p4 commands on the same Windows machine used to make p4 overlook a new
// link to a directory now and then, and so did the daemon.
func TestNewLinkIsSeenWhileOtherP4CommandsRun(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only p4 on Windows makes a test link in the temporary folder")
	}
	s := p4test.Start(t)
	c := s.Workspace(t, "ws")
	link := filepath.Join(c.Root, "dirlink")
	writeFile(t, filepath.Join(c.Root, "src", "a.c"), "x\n")
	if err := os.Symlink("src", link); err != nil {
		t.Skipf("cannot make symlinks here: %v", err)
	}

	// These use the ordinary temporary folder, like a user's own commands.
	ctx, stop := context.WithCancel(context.Background())
	var others sync.WaitGroup
	for range 3 {
		others.Go(func() {
			for ctx.Err() == nil {
				_ = exec.Command("p4", "-p", c.Port, "-u", c.User, "info").Run()
			}
		})
	}
	defer others.Wait()
	defer stop()

	for i := range 150 {
		got, err := c.Addable(ctx, nil, []string{link})
		require.NoError(t, err)
		require.Contains(t, got, strings.ToLower(link), "ask %d", i)
	}
}

func TestDirsOfAsksForWholeTreesOnlyWhereNothingIsSynced(t *testing.T) {
	root := filepath.Join(t.TempDir(), "WS")
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	depot := map[string]p4.DepotFile{key(at("src/a.c")): {}}

	assert.ElementsMatch(t, []p4.Dir{
		{Path: at("src")},
		{Path: at("Build"), Tree: true},
	}, dirsOf([]string{at("src/new.c"), at("Build/x/1.o"), at("Build/x/2.o"), at("Build/y/3.o")}, []string{root}, depot))

	assert.Equal(t, []p4.Dir{{Path: at("Build/x")}},
		dirsOf([]string{at("Build/x/1.o")}, []string{at("Build/x/1.o")}, nil),
		"a recheck of one file does not know what else is synced beside it")
}
