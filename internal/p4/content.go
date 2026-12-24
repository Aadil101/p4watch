package p4

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// FileType is the part of a Perforce file type that decides how the content on
// disk relates to the content the server stores.
type FileType uint8

const (
	Binary  FileType = iota // the same bytes, or a type we cannot convert
	Text                    // line endings are converted
	UTF8                    // Text, and a byte-order mark may be added
	UTF16                   // stored as UTF-8; line endings are converted
	Symlink                 // stored as the target and a newline
)

// parseFileType reads types such as "text+kx". Older servers put the modifiers
// in front instead, as in "kxtext".
func parseFileType(s string) FileType {
	base, _, _ := strings.Cut(s, "+")
	switch {
	case strings.HasSuffix(base, "text"), strings.HasSuffix(base, "unicode"):
		return Text
	case strings.HasSuffix(base, "utf8"):
		return UTF8
	case strings.HasSuffix(base, "utf16"):
		return UTF16
	case strings.HasSuffix(base, "symlink"):
		return Symlink
	default:
		return Binary
	}
}

// LineEnd is what p4 takes for a line ending when it reads a text file from the
// workspace. The server stores LF.
type LineEnd uint8

const (
	LF       LineEnd = iota // unix: nothing is converted
	CRLF                    // win
	CR                      // mac
	AnyBreak                // share: writes LF, but reads all three
)

// LineEnd asks the server for the workspace's LineEnd setting.
func (c *Client) LineEnd(ctx context.Context) (LineEnd, error) {
	cmd := exec.CommandContext(ctx, c.bin(), c.args("-ztag", "client", "-o")...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return LF, fmt.Errorf("p4 client: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	sc := bufio.NewScanner(&stdout)
	sc.Buffer(nil, 4*1024*1024) // a view line can be long
	for sc.Scan() {
		if key, val, ok := parseTag(strings.TrimRight(sc.Text(), "\r")); ok && key == "LineEnd" {
			return parseLineEnd(val, runtime.GOOS)
		}
	}
	if err := sc.Err(); err != nil {
		return LF, fmt.Errorf("p4 client scan: %w", err)
	}
	return LF, fmt.Errorf("p4 client: no LineEnd in the workspace settings")
}

func parseLineEnd(s, goos string) (LineEnd, error) {
	switch s {
	case "unix":
		return LF, nil
	case "win":
		return CRLF, nil
	case "mac":
		return CR, nil
	case "share":
		return AnyBreak, nil
	case "local":
		if goos == "windows" {
			return CRLF, nil
		}
		return LF, nil
	default:
		return LF, fmt.Errorf("p4 client: unknown LineEnd %q", s)
	}
}
