package p4test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
)

// Churn makes random changes to a workspace, some of them through Perforce and
// some of them submitted by another user.
type Churn struct {
	Mine *p4.Client // the workspace under test, synced to some initial files
	Log  []string   // the operations so far, for failure messages

	rng *rand.Rand
	ops []op
}

type op struct {
	name string
	do   func()
}

// Step performs one random operation.
func (c *Churn) Step() {
	o := c.ops[c.rng.IntN(len(c.ops))]
	c.Log = append(c.Log, o.name)
	o.do()
}

// NewChurn starts a server with some files in it. The same seed performs the
// same operations.
func NewChurn(t *testing.T, seed uint64) *Churn {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 0))
	srv := Start(t)
	mine, theirs := srv.Workspace(t, "mine"), srv.Workspace(t, "theirs")

	// Small name pools, so operations keep landing on the same files and on
	// names that switch between being a file and being a directory. The odd
	// characters are ones Perforce treats as syntax.
	dirs := []string{"a", "b", filepath.Join("a", "x"), filepath.Join("a", "x", "y"), filepath.Join("b", "z@1")}
	names := []string{"f1", "f2", "f#3%.txt", "Mixed Case", "x", "ignored"}
	pick := func(from []string) string { return from[rng.IntN(len(from))] }
	file := func(c *p4.Client) string { return filepath.Join(c.Root, pick(dirs), pick(names)) }
	content := func() []byte { return []byte(fmt.Sprintf("content %d\n", rng.IntN(4))) }
	write := func(p string) {
		// Any of these can fail when a name is taken by the other kind of
		// entry. That is fine: the comparison only cares about what is there.
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
			_ = os.Chmod(p, 0o644)
		}
		_ = os.WriteFile(p, content(), 0o644)
	}
	submit := func(c *p4.Client) {
		srv.Try(c.Client, "reconcile", "-f", "-I", filepath.Join(c.Root, "..."))
		srv.Try(c.Client, "submit", "-d", "change")
	}

	// Someone else submits "ignored" files all the same, so they come and go as
	// synced files as well as ignored ones.
	_ = os.WriteFile(filepath.Join(theirs.Root, ".p4ignore"), []byte("ignored\n"), 0o644)
	for range 12 {
		write(file(theirs))
	}
	submit(theirs)
	srv.Try(mine.Client, "sync")

	// A p4 command can change what the workspace has synced without touching any
	// file, which leaves nothing to react to until the backstop. That is a
	// documented gap, so follow each one with a change that starts a pass.
	perforce := func(args ...string) {
		srv.Try(mine.Client, args...)
		// Finding a directory where a file should be, p4 can take away the
		// permissions that make it usable. Put them back.
		_ = filepath.WalkDir(mine.Root, func(path string, d os.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o755)
			}
			return nil
		})
		_ = os.WriteFile(filepath.Join(mine.Root, "nudge"), []byte(time.Now().String()), 0o644)
	}
	ops := []op{
		{"write", func() { write(file(mine)) }},
		{"write", func() { write(file(mine)) }},
		{"remove file", func() { _ = os.Remove(file(mine)) }},
		{"remove tree", func() { _ = os.RemoveAll(filepath.Join(mine.Root, pick(dirs))) }},
		{"rename tree", func() {
			_ = os.Rename(filepath.Join(mine.Root, pick(dirs)), filepath.Join(mine.Root, pick(dirs), pick(names)))
		}},
		{"replace by rename", func() {
			tmp := filepath.Join(mine.Root, "tmp")
			_ = os.WriteFile(tmp, content(), 0o644)
			_ = os.Rename(tmp, file(mine))
		}},
		{"submit by someone else", func() { write(file(theirs)); submit(theirs) }},
		{"sync", func() { perforce("sync") }},
		{"force sync", func() { perforce("sync", "-f") }},
		// Without a path, clean looks in the current directory, not the workspace.
		{"revert to synced", func() { perforce("clean", "//"+mine.Client+"/...") }},
	}
	return &Churn{Mine: mine, rng: rng, ops: ops}
}
