package reconcile

import (
	"bytes"
	"encoding/binary"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf16"

	"github.com/Aadil101/p4watch/internal/p4"
	"github.com/Aadil101/p4watch/internal/p4test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func toUTF16(s string, order binary.AppendByteOrder, bom bool) string {
	units := utf16.Encode([]rune(s))
	if bom {
		units = append([]uint16{0xFEFF}, units...)
	}
	var b []byte
	for _, u := range units {
		b = order.AppendUint16(b, u)
	}
	return string(b)
}

// p4 reconcile is the authority on what counts as a change, so ask it. Every
// variant is written over its own synced file, in a workspace with each LineEnd
// setting, and both tools must name the same files.
func TestRunAgreesWithP4ReconcileOnConvertedFiles(t *testing.T) {
	const bom = "\uFEFF"
	const wide = "hi é😀\nyo\n"
	kinds := []struct {
		typ, stored string // what is submitted, from a workspace that converts nothing
		variants    []string
	}{
		{"text", "one\ntwo\n", []string{
			"one\ntwo\n", "one\r\ntwo\r\n", "one\r\ntwo\n", "one\r\r\ntwo\r\n", "one\rtwo\r",
			"one\r\ntwo\r", "one\r\ntwo", "one\r\nTWO\r\n", bom + "one\ntwo\n", "",
		}},
		{"text", "a\rb\n", []string{"a\rb\n", "a\rb\r\n", "a\nb\n"}},
		{"text+k", "// $Id$ $Change$\n", nil},
		{"binary", "a\r\nb\n", []string{"a\r\nb\n", "a\nb\n", "a\r\nb\r\n"}},
		{"utf8", "hi é\nyo\n", []string{
			"hi é\nyo\n", bom + "hi é\nyo\n", bom + "hi é\r\nyo\r\n", bom + "hi e\nyo\n",
		}},
		{"utf16", toUTF16(wide, binary.LittleEndian, true), []string{
			toUTF16(wide, binary.LittleEndian, true), toUTF16(wide, binary.BigEndian, true),
			toUTF16(wide, binary.LittleEndian, false),
			toUTF16(strings.ReplaceAll(wide, "\n", "\r\n"), binary.LittleEndian, true),
			toUTF16("ho é😀\nyo\n", binary.LittleEndian, true), wide,
		}},
		// Each of these is one unit in UTF-16 and three bytes in UTF-8.
		{"utf16", toUTF16("日本語日本語\n", binary.LittleEndian, true), nil},
	}

	s := p4test.Start(t)
	seed := s.WorkspaceWithLineEnd(t, "seed", "unix")
	variants := map[string]string{} // name -> what to write over it
	add := func(name, typ, content string) {
		p := filepath.Join(seed.Root, name)
		writeFile(t, p, content)
		s.Run(t, seed.Client, "", "add", "-t", typ, p)
	}
	for i, k := range kinds {
		add(string(rune('a'+i))+"-synced", k.typ, k.stored)
		for j, v := range k.variants {
			name := string(rune('a'+i)) + "-" + string(rune('0'+j))
			add(name, k.typ, k.stored)
			variants[name] = v
		}
	}
	links := os.Symlink("a-synced", filepath.Join(seed.Root, "link")) == nil // Windows may not allow it
	if links {
		require.NoError(t, os.Symlink(filepath.Join("sub", "gone"), filepath.Join(seed.Root, "link-dangling")))
		require.NoError(t, os.Symlink("a-synced", filepath.Join(seed.Root, "link-moved")))
		require.NoError(t, os.Symlink("a-synced", filepath.Join(seed.Root, "link-to-file")))
		s.Run(t, seed.Client, "", "add", filepath.Join(seed.Root, "link"), filepath.Join(seed.Root, "link-dangling"),
			filepath.Join(seed.Root, "link-moved"), filepath.Join(seed.Root, "link-to-file"))
		add("file-to-link", "text", "x\n")
	}
	s.Run(t, seed.Client, "", "submit", "-d", "first")

	for _, lineEnd := range []string{"local", "unix", "win", "mac", "share"} {
		t.Run(lineEnd, func(t *testing.T) {
			ws := s.WorkspaceWithLineEnd(t, "ws-"+lineEnd, lineEnd)
			s.Run(t, ws.Client, "", "sync")
			// Under mac and share, p4 reconcile itself objects to the lone CR in
			// the "b" files, so agreeing with it is the test there too.
			assertP4Agrees(t, s, ws, "freshly synced")

			for name, content := range variants {
				p := filepath.Join(ws.Root, name)
				require.NoError(t, os.Chmod(p, 0o644))
				writeFile(t, p, content)
			}
			if links {
				replace := func(name string, with func(p string)) {
					p := filepath.Join(ws.Root, name)
					_ = os.Chmod(p, 0o644)
					require.NoError(t, os.Remove(p))
					with(p)
				}
				replace("link-moved", func(p string) { require.NoError(t, os.Symlink("a-0", p)) })
				replace("link-to-file", func(p string) { writeFile(t, p, "a-synced\n") })
				replace("file-to-link", func(p string) { require.NoError(t, os.Symlink("a-synced", p)) })
			}
			got := assertP4Agrees(t, s, ws, "after writing the variants")
			assert.NotEmpty(t, got)
		})
	}
}

// assertP4Agrees makes one pass, checks it against p4 reconcile, and returns it.
//
// Only p4 may be asked again. On Windows it has reported symlinks it had just
// synced as changed, then not reported them moments later. A disagreement that
// lasts is still a failure.
func assertP4Agrees(t *testing.T, s *p4test.Server, c *p4.Client, when string) map[string]string {
	t.Helper()
	got := dirty(t, c)
	want := p4Dirty(t, s, c)
	for deadline := time.Now().Add(10 * time.Second); !maps.Equal(want, got) && time.Now().Before(deadline); {
		time.Sleep(250 * time.Millisecond)
		want = p4Dirty(t, s, c)
	}
	assert.Equal(t, want, got, when)
	return got
}

// p4Dirty is dirty as p4 reconcile sees it.
func p4Dirty(t *testing.T, s *p4test.Server, c *p4.Client) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, line := range strings.Split(s.Run(t, c.Client, "", "reconcile", "-n", "//"+c.Client+"/..."), "\n") {
		if path, what, ok := strings.Cut(strings.TrimSpace(line), "#"); ok {
			_, kind, _ := strings.Cut(what, "opened for ")
			got[strings.ToLower(path[strings.LastIndex(path, "/")+1:])] = kind
		}
	}
	return got
}

// A line ending can straddle two reads.
func TestCopyStoredDoesNotDependOnReadSizes(t *testing.T) {
	const in = "a\r\nb\rc\r\r\nd\n\r"
	for le, want := range map[p4.LineEnd]string{
		p4.LF:       in,
		p4.CRLF:     "a\nb\rc\r\nd\n\r",
		p4.CR:       "a\n\nb\nc\n\n\nd\n\n",
		p4.AnyBreak: "a\nb\nc\n\nd\n\n",
	} {
		var whole, single bytes.Buffer
		require.NoError(t, copyStored(&whole, strings.NewReader(in), p4.Text, le))
		require.NoError(t, copyStored(&single, iotest.OneByteReader(strings.NewReader(in)), p4.Text, le))
		assert.Equal(t, want, whole.String(), "LineEnd %d", le)
		assert.Equal(t, want, single.String(), "LineEnd %d, one byte at a time", le)
	}
}
