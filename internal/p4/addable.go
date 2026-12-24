package p4

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// Dir names files to ask Addable about: the ones directly in Path, or with Tree
// set, everything beneath it.
type Dir struct {
	Path string
	Tree bool
}

// Addable returns the local files in dirs that Perforce would offer to add. What
// it leaves out is ignored (.p4ignore), outside the workspace's view, or already
// opened; see Opened for the last. links are symbolic links to ask about by name,
// because asking for the files in a directory leaves out links to directories.
//
// Other files are only ever asked about by directory. Given a single name with a
// character that Perforce treats as syntax, p4 can leave the file out without a
// word, which here would hide a change.
//
// Keys are case-folded as in DepotState. This lists directories but reads no
// file that the workspace has synced.
func (c *Client) Addable(ctx context.Context, dirs []Dir, links []string) (map[string]struct{}, error) {
	var in strings.Builder
	for _, d := range dirs {
		if strings.ContainsAny(d.Path, "\r\n") {
			return nil, fmt.Errorf("p4 reconcile: path contains a line break: %q", d.Path)
		}
		wildcard := "*"
		if d.Tree {
			wildcard = "..."
		}
		in.WriteString(strings.TrimSuffix(escapePath.Replace(d.Path), string(filepath.Separator)))
		in.WriteByte(filepath.Separator)
		in.WriteString(wildcard)
		in.WriteByte('\n')
	}
	for _, p := range links {
		if strings.ContainsAny(p, "\r\n") {
			return nil, fmt.Errorf("p4 reconcile: path contains a line break: %q", p)
		}
		in.WriteString(escapePath.Replace(p))
		in.WriteByte('\n')
	}
	// -n only previews. -f allows names with characters Perforce treats as syntax.
	cmd := exec.CommandContext(ctx, c.bin(), c.args("-x", "-", "-ztag", "reconcile", "-n", "-a", "-f")...)
	// From inside the workspace, so that a P4CONFIG file there applies. It may say
	// what the ignore files are called.
	cmd.Dir = c.Root
	cmd.Stdin = strings.NewReader(in.String())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("p4 reconcile: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	found := clientFiles(stdout.String())
	for line := range strings.SplitSeq(stderr.String(), "\n") {
		line = strings.TrimSpace(line)
		if path, ok := strings.CutSuffix(line, " - can't reconcile filename with illegal characters."); ok {
			found[normPath(path)] = struct{}{} // it cannot be added, but it is there
		} else if line != "" && !meansNothingToAdd(line) {
			return nil, fmt.Errorf("p4 reconcile: %s", line)
		}
	}
	return found, nil
}

// meansNothingToAdd reports whether a p4 warning only says that there is nothing
// to add at a path.
func meansNothingToAdd(warning string) bool {
	return strings.HasSuffix(strings.ToLower(warning), "no file(s) to reconcile.") ||
		strings.HasSuffix(warning, "file(s) not in client view.")
}

// Opened returns the local files that are opened in the workspace, for example
// with p4 add. Keys are case-folded as in DepotState.
func (c *Client) Opened(ctx context.Context) (map[string]struct{}, error) {
	whole := fmt.Sprintf("//%s/...", c.Client)
	cmd := exec.CommandContext(ctx, c.bin(), c.args("-ztag", "fstat", "-Ro", "-T", "clientFile", whole)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("p4 fstat -Ro: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	for line := range strings.SplitSeq(stderr.String(), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !meansAbsent(line) && !strings.HasSuffix(line, "file(s) not opened on this client.") {
			return nil, fmt.Errorf("p4 fstat -Ro: %s", line)
		}
	}
	return clientFiles(stdout.String()), nil
}

// clientFiles collects the clientFile fields of tagged output.
func clientFiles(out string) map[string]struct{} {
	files := make(map[string]struct{})
	for line := range strings.SplitSeq(out, "\n") {
		if key, val, ok := parseTag(strings.TrimRight(line, "\r")); ok && key == "clientFile" {
			files[normPath(val)] = struct{}{}
		}
	}
	return files
}
