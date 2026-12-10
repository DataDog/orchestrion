// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package archive

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type entry struct {
	name string
	data string
}

func readAll(t *testing.T, r io.Reader) ([]entry, error) {
	t.Helper()
	rd := NewReader(r)
	var entries []entry
	for {
		hdr, err := rd.Next()
		if err == io.EOF {
			return entries, nil
		}
		if err != nil {
			return entries, err
		}
		data, err := io.ReadAll(rd)
		if err != nil {
			return entries, err
		}
		require.Len(t, data, int(hdr.Size))
		entries = append(entries, entry{hdr.Name, string(data)})
	}
}

func TestWriterReaderRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(globalHeader)
	wr := NewWriter(&buf)
	want := []entry{{"odd", "abc"}, {"empty", ""}, {"even", "abcd"}, {"split", "hello, world!"}}
	for _, e := range want {
		require.NoError(t, wr.WriteHeader(&Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data))}))
		// Write in two parts: the padding byte must only follow the last one.
		half := len(e.data) / 2
		_, err := io.WriteString(wr, e.data[:half])
		require.NoError(t, err)
		_, err = io.WriteString(wr, e.data[half:])
		require.NoError(t, err)
	}
	assert.Zero(t, (buf.Len()-len(globalHeader))%2, "entries must be padded to an even size")

	got, err := readAll(t, bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	// A reader that cannot seek skips unread entries by reading them.
	rd := NewReader(io.MultiReader(bytes.NewReader(buf.Bytes())))
	var names []string
	for {
		hdr, err := rd.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	assert.Equal(t, []string{"odd", "empty", "even", "split"}, names)
}

func TestWriterTooLong(t *testing.T) {
	var buf bytes.Buffer
	wr := NewWriter(&buf)
	require.NoError(t, wr.WriteHeader(&Header{Name: "entry", Mode: 0o644, Size: 2}))
	n, err := wr.Write([]byte("abc"))
	assert.Equal(t, 2, n)
	assert.ErrorIs(t, err, ErrWriteTooLong)
}

func TestWriterInvalidHeader(t *testing.T) {
	wr := NewWriter(io.Discard)
	for _, hdr := range []Header{
		{Name: "", Size: 1},
		{Name: "name with space", Size: 1},
		{Name: "a-name-that-is-too-long", Size: 1},
		{Name: "negative", Size: -1},
	} {
		assert.ErrorIs(t, wr.WriteHeader(&hdr), ErrInvalidHeader, "%+v", hdr)
	}
}

func TestReaderInvalidInput(t *testing.T) {
	header := func(name, size, trailer string) string {
		return globalHeader + padRight(name, 16) + padRight("0", 12) + padRight("0", 6) + padRight("0", 6) +
			padRight("644", 8) + padRight(size, 10) + trailer
	}
	for name, tc := range map[string]struct {
		input string
		err   error
	}{
		"not an archive":    {"hello, world", ErrNotArchive},
		"empty input":       {"", ErrNotArchive},
		"negative size":     {header("entry", "-1", headerTrailer), ErrInvalidHeader},
		"non-numeric size":  {header("entry", "1x", headerTrailer), ErrInvalidHeader},
		"bad trailer":       {header("entry", "1", "xx") + "a\n", ErrInvalidHeader},
		"truncated header":  {globalHeader + "entry   ", ErrInvalidHeader},
		"truncated entry":   {header("entry", "10", headerTrailer) + "abc", io.ErrUnexpectedEOF},
		"empty entry name":  {header("", "0", headerTrailer), ErrInvalidHeader},
		"size beyond input": {header("entry", "9999999999", headerTrailer), io.ErrUnexpectedEOF},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readAll(t, io.MultiReader(strings.NewReader(tc.input)))
			assert.ErrorIs(t, err, tc.err)
		})
	}
}

func padRight(s string, n int) string {
	return s + strings.Repeat(" ", n-len(s))
}

// TestGoToolchainArchive checks that archives written by the Go toolchain can
// be read, and that [Writer] encodes headers exactly like the Go toolchain.
func TestGoToolchainArchive(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "subject.go")
	require.NoError(t, os.WriteFile(source, []byte("package subject\nconst Value = 42\n"), 0o644))
	archive := filepath.Join(dir, "subject.a")
	output, err := exec.Command("go", "tool", "compile", "-p", "subject", "-pack", "-o", archive, source).CombinedOutput()
	require.NoError(t, err, string(output))
	contents, err := os.ReadFile(archive)
	require.NoError(t, err)

	rd := NewReader(bytes.NewReader(contents))
	offset := len(globalHeader)
	var names []string
	for {
		hdr, err := rd.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
		assert.Equal(t, int64(0o644), hdr.Mode)

		var buf bytes.Buffer
		require.NoError(t, NewWriter(&buf).WriteHeader(hdr))
		assert.Equal(t, string(contents[offset:offset+headerSize]), buf.String())
		offset += headerSize + int(hdr.Size+hdr.Size%2)
	}
	assert.Equal(t, []string{"__.PKGDEF", "_go_.o"}, names)
	assert.Equal(t, len(contents), offset)
}
