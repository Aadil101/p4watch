package p4

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFileType(t *testing.T) {
	for in, want := range map[string]FileType{
		"text": Text, "text+kx": Text, "kxtext": Text, "unicode": Text,
		"utf8": UTF8, "utf16+x": UTF16, "symlink": Symlink,
		"binary+F": Binary, "ubinary": Binary, "apple": Binary, "": Binary,
	} {
		assert.Equal(t, want, parseFileType(in), "%q", in)
	}
}

func TestLocalLineEndFollowsThePlatform(t *testing.T) {
	win, err := parseLineEnd("local", "windows")
	require.NoError(t, err)
	assert.Equal(t, CRLF, win)

	mac, err := parseLineEnd("local", "darwin")
	require.NoError(t, err)
	assert.Equal(t, LF, mac)

	_, err = parseLineEnd("something new", "windows")
	assert.Error(t, err, "guessing could hide a change")
}
