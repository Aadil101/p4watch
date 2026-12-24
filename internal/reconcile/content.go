package reconcile

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/Aadil101/p4watch/internal/p4"
)

// Perforce does not always put on disk the bytes it stores. Syncing a text file
// converts its line endings to suit the workspace, and some file types change
// their encoding too. The size and digest the server reports are for the stored
// form, so a file has to be converted back before it can be compared.

// matches reports whether the file at path holds what the depot says it should,
// and whether the file had to be read to tell.
func matches(path string, info fs.FileInfo, want p4.DepotFile, le p4.LineEnd) (same, read bool, err error) {
	isLink := info.Mode()&fs.ModeSymlink != 0
	if isLink != (want.Type == p4.Symlink) {
		return false, false, nil // a link replaced a file, or the reverse
	}
	if isLink {
		target, err := os.Readlink(path)
		if err != nil {
			return false, false, err
		}
		sum := md5.Sum([]byte(filepath.ToSlash(target) + "\n"))
		return sameDigest(sum[:], want), true, nil
	}

	// Sizes settle most changed files without opening them. Converting back to
	// the stored form can only shrink a file, so one that is already too small
	// has changed. UTF-16 is the exception: it can be smaller than the UTF-8 that
	// is stored.
	size := info.Size()
	mayShrink := want.Type == p4.UTF8 || (want.Type == p4.Text && le != p4.LF)
	switch {
	case want.Type == p4.UTF16:
	case size < want.Size, size > want.Size && !mayShrink:
		return false, false, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return false, false, err
	}
	defer f.Close()

	h := md5.New()
	if err := copyStored(h, f, want.Type, le); err != nil {
		return false, true, err
	}
	return sameDigest(h.Sum(nil), want), true, nil
}

func sameDigest(sum []byte, want p4.DepotFile) bool {
	return strings.EqualFold(hex.EncodeToString(sum), want.Digest)
}

// copyStored copies a file's content from src to dst in the form the server
// stores it.
func copyStored(dst io.Writer, src io.Reader, typ p4.FileType, le p4.LineEnd) error {
	switch typ {
	case p4.Text:
	case p4.UTF8:
		// The byte-order mark is not stored. Sync may add one.
		r := bufio.NewReader(src)
		if head, _ := r.Peek(len(utf8BOM)); bytes.Equal(head, utf8BOM) {
			_, _ = r.Discard(len(utf8BOM))
		}
		src = r
	case p4.UTF16:
		raw, err := io.ReadAll(src)
		if err != nil {
			return err
		}
		text, err := utf16ToUTF8(raw)
		if err != nil {
			return err
		}
		src = strings.NewReader(text)
	default:
		_, err := io.Copy(dst, src)
		return err
	}
	if le == p4.LF {
		_, err := io.Copy(dst, src)
		return err
	}
	w := &lfWriter{dst: dst, le: le}
	if _, err := io.Copy(w, src); err != nil {
		return err
	}
	return w.flush()
}

var (
	utf8BOM     = []byte{0xEF, 0xBB, 0xBF}
	errNotUTF16 = errors.New("content is not UTF-16")
)

// utf16ToUTF8 converts b, which is little-endian unless its byte-order mark says
// otherwise. Content that is not UTF-16 is an error and must never be hashed as it
// is: a file rewritten as UTF-8 would match the stored digest and look clean.
func utf16ToUTF8(b []byte) (string, error) {
	if len(b)%2 != 0 {
		return "", errNotUTF16
	}
	var order binary.ByteOrder = binary.LittleEndian
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		b = b[2:]
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		order = binary.BigEndian
		b = b[2:]
	}
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = order.Uint16(b[2*i:])
	}
	runes := utf16.Decode(units)
	if !slices.Equal(utf16.Encode(runes), units) {
		return "", errNotUTF16 // decoding replaced something it could not read
	}
	return string(runes), nil
}

// lfWriter passes content on to dst with the workspace's line endings turned
// back into LF. Call flush at the end.
type lfWriter struct {
	dst    io.Writer
	le     p4.LineEnd
	heldCR bool // the last byte was a CR, and what follows decides its fate
	buf    []byte
}

func (w *lfWriter) Write(p []byte) (int, error) {
	n := len(p)
	out := w.buf[:0]
	for len(p) > 0 {
		if w.heldCR {
			w.heldCR = false
			if p[0] == '\n' && w.le != p4.CR {
				out = append(out, '\n')
				p = p[1:]
				continue
			}
			out = append(out, w.loneCR())
		}
		i := bytes.IndexByte(p, '\r')
		if i < 0 {
			out = append(out, p...)
			break
		}
		out = append(out, p[:i]...)
		w.heldCR = true
		p = p[i+1:]
	}
	w.buf = out
	if _, err := w.dst.Write(out); err != nil {
		return 0, err
	}
	return n, nil
}

func (w *lfWriter) flush() error {
	if !w.heldCR {
		return nil
	}
	w.heldCR = false
	_, err := w.dst.Write([]byte{w.loneCR()})
	return err
}

// loneCR is what a CR without an LF after it stands for.
func (w *lfWriter) loneCR() byte {
	if w.le == p4.CRLF {
		return '\r' // not a line ending here, so it is content
	}
	return '\n'
}
