// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellJoin(t *testing.T) {
	assert.Equal(t, "helm install a oci://r/c --set 'x=a b' ''", shellJoin([]string{"helm", "install", "a", "oci://r/c", "--set", "x=a b", ""}))
	assert.Equal(t, `echo 'it'\''s'`, shellJoin([]string{"echo", "it's"}))
}

func TestWriteValuesKeepsAFileThatExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ns", "rel.yaml")
	written, err := writeValues(path, "# header\n", map[string]any{"a": "b"})
	require.NoError(t, err)
	assert.True(t, written)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, os.WriteFile(path, []byte("a: edited\n"), 0o600))
	written, err = writeValues(path, "# header\n", map[string]any{"a": "b"})
	require.NoError(t, err)
	assert.False(t, written)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a: edited\n", string(data))
}

func TestReview(t *testing.T) {
	stub := func(in string, interactive bool) (*Migrator, *bytes.Buffer) {
		out := &bytes.Buffer{}
		return NewWithClients(Options{Out: out, In: strings.NewReader(in), Interactive: interactive}, nil, nil), out
	}
	failOnce := func() func() error {
		calls := 0
		return func() error {
			calls++
			if calls == 1 {
				return assert.AnError
			}
			return nil
		}
	}

	m, _ := stub("", false)
	require.ErrorContains(t, m.review(false, "go?", nil), "pass --yes")

	m, _ = stub("", false)
	require.ErrorIs(t, m.review(true, "go?", failOnce()), assert.AnError, "with --yes a failed check stops")

	m, out := stub("maybe\nyes\nyes\n", true)
	require.NoError(t, m.review(false, "go?", failOnce()))
	assert.Equal(t, 2, strings.Count(out.String(), "go?"), "an unknown answer asks again")
	assert.Contains(t, out.String(), "check them again")

	m, _ = stub("no\n", true)
	require.ErrorIs(t, m.review(false, "go?", nil), errStopped)

	m, _ = stub("", true)
	require.ErrorIs(t, m.review(false, "go?", nil), errStopped, "end of input stops")
}
