// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs_test

import (
	"go/importer"
	"go/token"
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/DataDog/orchestrion/internal/jobserver"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportData(t *testing.T) {
	ctx := t.Context()
	server, err := jobserver.New(ctx, nil)
	require.NoError(t, err)
	defer server.Shutdown()

	conn, err := server.Connect()
	require.NoError(t, err)
	defer conn.Close()

	dir, err := os.Getwd()
	require.NoError(t, err)

	req := pkgs.NewExportDataRequest(dir, []string{"fmt"}, "")
	resp, err := client.Request(ctx, conn, req)
	require.NoError(t, err)

	fmtEntry, ok := resp["fmt"]
	require.True(t, ok, "response must include fmt")
	assert.Equal(t, "fmt", fmtEntry.Name)
	require.NotEmpty(t, fmtEntry.ExportFile)

	// Transitive dependencies are also cached and returned.
	ioEntry, ok := resp["io"]
	require.True(t, ok, "response must include transitive dependency io")
	assert.Equal(t, "io", ioEntry.Name)
	require.NotEmpty(t, ioEntry.ExportFile)

	// Verify importer.ForCompiler decodes the returned export file on this Go toolchain.
	imp := importer.ForCompiler(token.NewFileSet(), runtime.Compiler, func(path string) (io.ReadCloser, error) {
		entry, found := resp[path]
		if !found {
			return nil, os.ErrNotExist
		}
		return os.Open(entry.ExportFile)
	})
	pkg, err := imp.Import("fmt")
	require.NoError(t, err)
	assert.Equal(t, "fmt", pkg.Name())
	assert.NotNil(t, pkg.Scope().Lookup("Println"))

	// A second request hits the jobserver cache and returns the same data.
	resp2, err := client.Request(ctx, conn, pkgs.NewExportDataRequest(dir, []string{"fmt", "io"}, ""))
	require.NoError(t, err)
	assert.Equal(t, fmtEntry, resp2["fmt"])
	assert.Equal(t, ioEntry, resp2["io"])
}
