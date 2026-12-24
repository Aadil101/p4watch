// Package p4 is the deliberate boundary between p4watch and the proprietary
// `p4` binary. Shelling out to `p4` is acceptable (lazygit shells out to `git`),
// but the boundary must be explicit and small. Everything that knows about
// Perforce command syntax lives here; nothing else does.
package p4

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Client identifies a Perforce connection + workspace.
type Client struct {
	Port   string // P4PORT, e.g. "localhost:1666"
	User   string // P4USER
	Client string // P4CLIENT (workspace name)
	Root   string // local workspace root
	Bin    string // path to the p4 executable ("" -> resolve "p4" on PATH)
}

// DepotFile is what the SERVER says a file should be: its size and content
// digest at the revision this workspace last synced. `p4 fstat -Ol` hands us
// these in bulk, so we never compute depot digests ourselves.
type DepotFile struct {
	Path   string // local path as Perforce spells it; servers can be case-sensitive
	Size   int64
	Digest string // uppercase MD5 hex, as Perforce reports it
	Type   FileType
}

func (c *Client) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "p4"
}

// args prepends the global connection flags so we never depend on ambient
// P4PORT/P4USER/P4CLIENT env: the daemon must be explicit about which server
// and workspace it speaks for.
func (c *Client) args(rest ...string) []string {
	a := []string{"-p", c.Port, "-u", c.User, "-c", c.Client}
	return append(a, rest...)
}

// command prepares one p4 command. All of them go through here.
//
// On Windows each gets a temporary folder that no other program uses. p4 seems
// to find out whether it can handle symlinks by making one in the temporary
// folder, always under the same name. When two p4 commands do that at once, one
// can conclude that it cannot, and then takes a link to a directory for a plain
// directory, which here would hide a new link. The daemon runs one p4 command at
// a time, so a folder per process is enough.
func (c *Client) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.bin(), c.args(args...)...)
	if runtime.GOOS == "windows" {
		// Made again every time, because cleanup tools delete old temporary
		// folders. If it cannot be made, the usual one is still good enough.
		dir := filepath.Join(os.TempDir(), fmt.Sprintf("p4watch-%d", os.Getpid()))
		if os.MkdirAll(dir, 0o700) == nil {
			cmd.Env = append(os.Environ(), "TMP="+dir, "TEMP="+dir)
		}
	}
	return cmd
}

// DepotState returns the server's view of the whole workspace, keyed by local
// path in a case-normalized form (NTFS is case-insensitive).
//
// It uses tagged output (`-ztag`) rather than -G marshalled Python dicts. The
// -ztag text parser is what v1 ships; switching to -G is known future work
// (see docs/adr/0002).
func (c *Client) DepotState(ctx context.Context) (map[string]DepotFile, error) {
	// -Ol  -> include fileSize + digest.
	// -T   -> restrict to the fields we parse, so a schema we don't expect
	//         can't inject surprise lines.
	// //client/...#have -> the whole workspace, in client syntax, at the
	//         revisions it has synced. Without #have, fstat describes the head
	//         revision, so another user's submit would look like a local change,
	//         and a local change that happens to match head would look clean.
	//         With it, the head* fields describe the synced revision too.
	whole := fmt.Sprintf("//%s/...#have", c.Client)
	cmd := c.command(ctx, append(fstatArgs, whole)...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("p4 fstat: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parseFstat(&stdout)
}

// fstatArgs asks for exactly the fields parseFstat reads.
var fstatArgs = []string{"-ztag", "fstat", "-Ol", "-T", "clientFile fileSize digest headAction headType"}

// DepotStateUnder is DepotState restricted to the given local paths and
// anything beneath them. A path the workspace has not synced is simply absent
// from the result. Anything else p4 complains about is an error, so a caller
// never mistakes a failed query for "the depot has nothing here".
//
// The result can hold entries outside the requested paths: a local name may
// contain "...", which Perforce reads as a wildcard and offers no way to escape.
func (c *Client) DepotStateUnder(ctx context.Context, paths []string) (map[string]DepotFile, error) {
	// Paths go over stdin, one per line, so the command line cannot overflow.
	var in strings.Builder
	for _, p := range paths {
		if strings.ContainsAny(p, "\r\n") {
			return nil, fmt.Errorf("p4 fstat: path contains a line break: %q", p)
		}
		p = escapePath.Replace(p)
		in.WriteString(p)
		in.WriteString("#have\n")
		in.WriteString(p)
		in.WriteByte(filepath.Separator)
		in.WriteString("...#have\n")
	}
	cmd := c.command(ctx, append([]string{"-x", "-"}, fstatArgs...)...)
	cmd.Stdin = strings.NewReader(in.String())

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("p4 fstat: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	for line := range strings.SplitSeq(stderr.String(), "\n") {
		if line = strings.TrimSpace(line); line != "" && !meansAbsent(line) {
			return nil, fmt.Errorf("p4 fstat: %s", line)
		}
	}
	return parseFstat(&stdout)
}

// escapePath encodes the characters Perforce treats as syntax in a file
// argument.
var escapePath = strings.NewReplacer("%", "%25", "@", "%40", "#", "%23", "*", "%2A")

// meansAbsent reports whether a p4 warning only says that the workspace has no
// synced file at the path asked about.
func meansAbsent(warning string) bool {
	return strings.HasSuffix(warning, "file(s) not on client.") ||
		strings.HasSuffix(warning, "file(s) not in client view.") ||
		strings.HasSuffix(warning, "no such file(s).")
}

// parseFstat reads the tagged records of an fstat run with fstatArgs.
func parseFstat(r io.Reader) (map[string]DepotFile, error) {
	out := make(map[string]DepotFile)
	var rec struct {
		clientFile string
		size       int64
		digest     string
		action     string
		typ        FileType
		haveSize   bool
	}
	flush := func() {
		// Skip anything the server can't give us a concrete size+digest for:
		// deletes (headAction delete) and non-comparable types.
		// A record we can't compare is not a clean/dirty signal; it's absence.
		if rec.clientFile != "" && rec.haveSize && rec.digest != "" &&
			!strings.Contains(rec.action, "delete") {
			out[normPath(rec.clientFile)] = DepotFile{Path: rec.clientFile, Size: rec.size, Digest: rec.digest, Type: rec.typ}
		}
		rec.clientFile, rec.size, rec.digest, rec.action, rec.typ, rec.haveSize = "", 0, "", "", Binary, false
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024) // paths can be long
	for sc.Scan() {
		line := sc.Text()
		if line == "" { // blank line terminates a record in -ztag output
			flush()
			continue
		}
		key, val, ok := parseTag(line)
		if !ok {
			continue
		}
		switch key {
		case "clientFile":
			rec.clientFile = val
		case "fileSize":
			if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				rec.size, rec.haveSize = n, true
			}
		case "digest":
			rec.digest = strings.ToUpper(val)
		case "headAction":
			rec.action = val
		case "headType":
			rec.typ = parseFileType(val)
		}
	}
	flush() // last record may not be followed by a blank line
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("p4 fstat scan: %w", err)
	}
	return out, nil
}

// parseTag splits a `-ztag` line of the form "... key value" into (key, value).
// Perforce prefixes every tagged field with "... ".
func parseTag(line string) (key, val string, ok bool) {
	const prefix = "... "
	if !strings.HasPrefix(line, prefix) {
		return "", "", false
	}
	// With no space, the key is present and its value is empty.
	key, val, _ = strings.Cut(line[len(prefix):], " ")
	return key, val, true
}

// normPath case-folds a local path so lookups survive NTFS case-insensitivity.
// It does NOT alter separators; clientFile is already in OS-native form.
func normPath(p string) string {
	return strings.ToLower(p)
}
