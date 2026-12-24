package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnsetNamesTheFlagsWithoutAValue(t *testing.T) {
	fs := flag.NewFlagSet("p4watchd", flag.ContinueOnError)
	fs.String("root", "", "")
	fs.String("p4user", "", "")
	fs.String("p4client", "", "")
	require.NoError(t, fs.Parse([]string{"-root", "/ws", "-p4client="}))

	assert.Equal(t, []string{"-p4user", "-p4client"}, unset(fs, "root", "p4user", "p4client"))
	assert.Empty(t, unset(fs, "root"))
}
