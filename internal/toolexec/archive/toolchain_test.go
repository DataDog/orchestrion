// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package archive

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anchore/ar"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGoToolchainArchive checks that archives written by the Go toolchain can
// be read, and that the Go toolchain can read an archive after an entry is
// appended to it, the way orchestrion attaches its metadata.
func TestGoToolchainArchive(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "subject.go")
	require.NoError(t, os.WriteFile(source, []byte("package subject\nconst Value = 42\n"), 0o644))
	archive := filepath.Join(dir, "subject.a")
	output, err := exec.Command("go", "tool", "compile", "-p", "subject", "-pack", "-o", archive, source).CombinedOutput()
	require.NoError(t, err, string(output))

	// An odd size checks that the entry is padded the way the toolchain expects.
	metadata := "orchestrion metadata\n"
	file, err := os.OpenFile(archive, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	wr := ar.NewWriter(file)
	require.NoError(t, wr.WriteHeader(&ar.Header{Name: "metadata", Mode: 0o644, Size: int64(len(metadata))}))
	_, err = io.WriteString(wr, metadata)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	output, err = exec.Command("go", "tool", "pack", "t", archive).CombinedOutput()
	require.NoError(t, err, string(output))
	assert.Equal(t, []string{"__.PKGDEF", "_go_.o", "metadata"}, strings.Fields(string(output)))

	file, err = os.Open(archive)
	require.NoError(t, err)
	defer file.Close()
	rd, err := ar.NewReader(file)
	require.NoError(t, err)
	var names []string
	for {
		hdr, err := rd.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
		data, err := io.ReadAll(rd)
		require.NoError(t, err)
		require.Len(t, data, int(hdr.Size))
		if hdr.Name == "metadata" {
			assert.Equal(t, metadata, string(data))
		}
	}
	assert.Equal(t, []string{"__.PKGDEF", "_go_.o", "metadata"}, names)
}
