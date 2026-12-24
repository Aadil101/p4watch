// Package reconcile computes the set of workspace files that differ from what
// Perforce has on the server. It is the correctness core of p4watch: given the
// server's view (from package p4) and the files on disk, it decides what is
// "dirty": changed, added, or deleted relative to the depot.
//
// The server hands us a size and digest per file. If the size on disk rules out
// a match, the file is dirty and is never opened. Otherwise only the content can
// tell, so the file is read, converted to the form the server stores (see
// content.go), and hashed. In a mostly
// clean workspace that is nearly every file, so a full pass costs about one read
// of the workspace. Recheck avoids that cost by looking only at the given paths.
package reconcile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Aadil101/p4watch/internal/p4"
)

// Kind classifies why a path is dirty. Kept coarse on purpose; p4watch reports
// status, it does not stage changelists.
type Kind uint8

const (
	Modified Kind = iota // exists on disk and in depot, content differs
	Added                // exists on disk, not synced, and could be added
	Deleted              // in depot, missing on disk
)

func (k Kind) String() string {
	switch k {
	case Added:
		return "add"
	case Deleted:
		return "delete"
	default:
		return "edit"
	}
}

// Change is one dirty path. Path is the on-disk path in native form, with its
// real spelling: it may be sent back to a case-sensitive server.
type Change struct {
	Path string
	Kind Kind
}

// Result is the dirty set after a pass, plus the numbers that let the daemon
// report honestly about how the answer was produced. After a Recheck, Walked,
// Hashed, and Took describe only the recheck; DepotFiles is still the count from
// the last full pass.
type Result struct {
	Changes    []Change
	DepotFiles int           // files the server knows about (comparable)
	Walked     int           // files seen on disk
	Hashed     int           // files we had to read to settle (size did not rule out a match)
	Took       time.Duration // wall time of the pass
	At         time.Time     // when the pass completed
	FullAt     time.Time     // when the last pass over the whole workspace completed

	lineEnd p4.LineEnd // the workspace setting as of the last full pass
}

// Count is the O(1) question a shell prompt asks: how many files are dirty.
func (r Result) Count() int { return len(r.Changes) }

// Run performs one full reconcile: pull depot state, walk the tree, diff.
//
// This is the whole-workspace pass, and the source of truth: it depends on no
// filesystem event and no earlier result. Recheck is the cheap alternative for
// when the changed paths are known.
func Run(ctx context.Context, c *p4.Client) (Result, error) {
	start := time.Now()
	depot, err := c.DepotState(ctx)
	if err != nil {
		return Result{}, err
	}
	le, err := c.LineEnd(ctx)
	if err != nil {
		return Result{}, err
	}
	roots := []string{c.Root}
	res, err := diff(ctx, roots, depot, le)
	if err != nil {
		return Result{}, err
	}
	if res.Changes, err = dropUnaddable(ctx, c, res.Changes, roots, depot); err != nil {
		return Result{}, err
	}
	res.FullAt = res.At
	res.lineEnd = le
	res.Took = time.Since(start)
	return res, nil
}

// Recheck updates prev by re-deciding only the given paths and whatever is
// beneath them. Nothing about those paths is carried over: disk and depot state
// are both read again, so it does not matter what kind of change prompted the
// recheck, how often it is repeated, or whether a path used to be a directory.
//
// Depot state is asked for rather than remembered because a sync changes both
// sides. Comparing newly synced files against a remembered baseline would report
// every one of them as a local edit.
//
// It fails if it cannot tell whether a path exists, for example under a
// directory it may not read. Run is then the way to get an answer.
//
// The one thing that is remembered is the LineEnd setting, which hardly ever
// changes. A full pass reads it again.
//
// prev is not modified, so it can keep being served while this runs.
func Recheck(ctx context.Context, c *p4.Client, prev Result, paths []string) (Result, error) {
	start := time.Now()
	for _, p := range paths {
		_, err := os.Lstat(p)
		// ENOTDIR: a parent directory has been replaced by a file.
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return Result{}, err
		}
	}
	depot, err := c.DepotStateUnder(ctx, paths)
	if err != nil {
		return Result{}, err
	}
	in := newScope(paths)
	for key := range depot {
		if !in.covers(key) {
			delete(depot, key)
		}
	}
	res, err := diff(ctx, paths, depot, prev.lineEnd)
	if err != nil {
		return Result{}, err
	}
	if res.Changes, err = dropUnaddable(ctx, c, res.Changes, paths, depot); err != nil {
		return Result{}, err
	}
	for _, ch := range prev.Changes {
		if !in.covers(strings.ToLower(ch.Path)) {
			res.Changes = append(res.Changes, ch)
		}
	}
	sortChanges(res.Changes)
	res.DepotFiles = prev.DepotFiles
	res.FullAt = prev.FullAt
	res.lineEnd = prev.lineEnd
	res.Took = time.Since(start)
	return res, nil
}

// scope is a set of case-folded paths, each standing for itself and everything
// beneath it.
type scope map[string]struct{}

func newScope(paths []string) scope {
	s := make(scope, len(paths))
	for _, p := range paths {
		s[strings.ToLower(p)] = struct{}{}
	}
	return s
}

// covers reports whether key is one of the paths or beneath one. It climbs from
// key to the root, so the cost is the depth of the path, not the size of s.
func (s scope) covers(key string) bool {
	for {
		if _, ok := s[key]; ok {
			return true
		}
		parent := filepath.Dir(key)
		if parent == key {
			return false
		}
		key = parent
	}
}

// Under returns a test for whether a file is one of paths or beneath one.
func Under(paths []string) func(path string) bool {
	in := newScope(paths)
	return func(path string) bool { return in.covers(strings.ToLower(path)) }
}

func sortChanges(chs []Change) {
	sort.Slice(chs, func(i, j int) bool { return chs[i].Path < chs[j].Path })
}

// diff is the pure reconcile core: given the server's view (depot) and the roots
// to walk, it produces the dirty set. It shells out to nothing, so it is the
// seam the tests drive directly with a hand-built depot map and a temp tree.
// Roots may overlap, be plain files, or not exist.
func diff(ctx context.Context, roots []string, depot map[string]p4.DepotFile, le p4.LineEnd) (Result, error) {
	start := time.Now()

	res := Result{DepotFiles: len(depot)}
	seen := make(map[string]struct{}, len(depot))

	visit := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip it, don't abort the whole pass
		}
		if d.IsDir() {
			// Perforce metadata dirs are not workspace content.
			if strings.HasPrefix(d.Name(), ".p4") {
				return filepath.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		key := strings.ToLower(path)
		if _, dup := seen[key]; dup {
			return nil // overlapping roots
		}
		seen[key] = struct{}{}
		res.Walked++

		want, known := depot[key]
		if !known {
			// On disk but the server has no comparable revision for it: added.
			res.Changes = append(res.Changes, Change{Path: path, Kind: Added})
			return nil
		}

		info, statErr := d.Info()
		if statErr != nil {
			// Vanished mid-walk. Treat as unknown-but-present rather than lying.
			res.Changes = append(res.Changes, Change{Path: path, Kind: Modified})
			return nil
		}
		same, read, err := matches(path, info, want, le)
		if read {
			res.Hashed++
		}
		if err != nil || !same {
			res.Changes = append(res.Changes, Change{Path: path, Kind: Modified})
		}
		return nil
	}
	for _, root := range roots {
		if err := filepath.WalkDir(root, visit); err != nil {
			return Result{}, err
		}
	}

	// Anything the server has that we never saw on disk is a local delete.
	for key, want := range depot {
		if _, ok := seen[key]; ok {
			continue
		}
		res.Changes = append(res.Changes, Change{Path: want.Path, Kind: Deleted})
	}

	sortChanges(res.Changes)
	res.Took = time.Since(start)
	res.At = time.Now()
	return res, nil
}
