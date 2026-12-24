package reconcile

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aadil101/p4watch/internal/p4"
)

// dropUnaddable removes the added files that could never be submitted from this
// workspace, because they are ignored (.p4ignore) or outside its view. Perforce
// decides which those are, so its rules are not repeated here.
//
// roots and depot are what the changes came from: every file beneath roots that
// the workspace has synced is in depot.
func dropUnaddable(ctx context.Context, c *p4.Client, changes []Change, roots []string, depot map[string]p4.DepotFile) ([]Change, error) {
	var added, links []string
	for _, ch := range changes {
		if ch.Kind != Added || strings.ContainsAny(ch.Path, "\r\n") {
			continue // p4 cannot be asked about a line break, so such a file stays
		}
		added = append(added, ch.Path)
		if info, err := os.Lstat(ch.Path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			links = append(links, ch.Path)
		}
	}
	if len(added) == 0 {
		return changes, nil
	}
	keep, err := c.Addable(ctx, dirsOf(added, roots, depot), links)
	if err != nil {
		return nil, err
	}
	missing := false
	for _, path := range added {
		if _, ok := keep[strings.ToLower(path)]; !ok {
			missing = true
			break
		}
	}
	if !missing {
		return changes, nil
	}
	// A file that is already opened for add is not offered again, but it is still
	// a change, even if an ignore rule matches it.
	opened, err := c.Opened(ctx)
	if err != nil {
		return nil, err
	}
	var kept []Change
	for _, ch := range changes {
		key := strings.ToLower(ch.Path)
		_, addable := keep[key]
		_, open := opened[key]
		if ch.Kind != Added || addable || open || strings.ContainsAny(ch.Path, "\r\n") {
			kept = append(kept, ch)
		}
	}
	return kept, nil
}

// dirsOf returns the directories to ask about to cover all the added files. A
// tree with nothing synced in it is asked about as a whole, because p4 passes
// over an ignored directory without listing the thousands of files that build
// output can hold.
func dirsOf(added, roots []string, depot map[string]p4.DepotFile) []p4.Dir {
	synced := make(map[string]struct{}) // directories with a synced file somewhere beneath
	for key := range depot {
		for dir := filepath.Dir(key); ; dir = filepath.Dir(dir) {
			if _, ok := synced[dir]; ok || dir == filepath.Dir(dir) {
				break
			}
			synced[dir] = struct{}{}
		}
	}
	in := newScope(roots)
	unsynced := func(dir string) bool { // known to hold nothing that is synced
		key := strings.ToLower(dir)
		_, ok := synced[key]
		return !ok && in.covers(key)
	}

	asked := make(map[string]struct{})
	var dirs []p4.Dir
	for _, path := range added {
		dir := filepath.Dir(path)
		tree := unsynced(dir)
		for tree {
			parent := filepath.Dir(dir)
			if parent == dir || !unsynced(parent) {
				break
			}
			dir = parent
		}
		if _, ok := asked[strings.ToLower(dir)]; !ok {
			asked[strings.ToLower(dir)] = struct{}{}
			dirs = append(dirs, p4.Dir{Path: dir, Tree: tree})
		}
	}
	return dirs
}
