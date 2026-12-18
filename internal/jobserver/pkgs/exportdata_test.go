// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs_test

import (
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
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

func TestExportDataEmptyEnv(t *testing.T) {
	ctx := t.Context()
	server, err := jobserver.New(ctx, nil)
	require.NoError(t, err)
	defer server.Shutdown()

	conn, err := server.Connect()
	require.NoError(t, err)
	defer conn.Close()

	dir, err := os.Getwd()
	require.NoError(t, err)

	for _, env := range [][]string{nil, {}} {
		resp, err := client.Request(ctx, conn, pkgs.ExportDataRequest{
			Dir:      dir,
			Env:      env,
			Patterns: []string{"fmt"},
		})
		require.NoError(t, err)
		fmtEntry, ok := resp["fmt"]
		require.True(t, ok, "response must include fmt")
		assert.Equal(t, "fmt", fmtEntry.Name)
		require.NotEmpty(t, fmtEntry.ExportFile)
	}
}

func TestExportDataForTest(t *testing.T) {
	ctx := t.Context()
	server, err := jobserver.New(ctx, nil)
	require.NoError(t, err)
	defer server.Shutdown()

	conn, err := server.Connect()
	require.NoError(t, err)
	defer conn.Close()

	modDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/testmod\n\ngo 1.24\n",
		"dep/dep.go": `package dep

func DepValue() int { return 1 }
`,
		"dep/dep_test.go": `package dep

func DepTestOnlySymbol() int { return 2 }
`,
		"pkg/pkg.go": `package pkg

import "example.com/testmod/dep"

func ProdSymbol() int { return dep.DepValue() }
`,
		"pkg/internal_test.go": `package pkg

import "testing"

func InternalTestSymbol() int { return 3 }

func TestInternal(t *testing.T) {}
`,
		"pkg/external_test.go": `package pkg_test

import (
	"testing"

	"example.com/testmod/pkg"
)

func ExternalTestSymbol() int { return pkg.ProdSymbol() }

func TestExternal(t *testing.T) {}
`,
		"other/other.go": `package other

func OtherSymbol() int { return 4 }
`,
	}
	for relPath, content := range files {
		fullPath := filepath.Join(modDir, relPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644))
	}

	importFromResp := func(t *testing.T, resp pkgs.ExportDataResponse, pkgPath string) *types.Package {
		t.Helper()
		imp := importer.ForCompiler(token.NewFileSet(), runtime.Compiler, func(path string) (io.ReadCloser, error) {
			entry, found := resp[path]
			if !found {
				return nil, os.ErrNotExist
			}
			return os.Open(entry.ExportFile)
		})
		pkg, err := imp.Import(pkgPath)
		require.NoError(t, err)
		return pkg
	}

	resp, err := client.Request(ctx, conn, pkgs.NewExportDataRequest(
		modDir,
		[]string{
			"example.com/testmod/pkg",
			"example.com/testmod/pkg_test",
			"example.com/testmod/dep",
			"example.com/testmod/other",
		},
		"example.com/testmod/pkg",
	))
	require.NoError(t, err)

	// Same-package test variant includes both production and test symbols.
	require.Contains(t, resp, "example.com/testmod/pkg")
	assert.Equal(t, "pkg", resp["example.com/testmod/pkg"].Name)
	testPkg := importFromResp(t, resp, "example.com/testmod/pkg")
	assert.NotNil(t, testPkg.Scope().Lookup("ProdSymbol"))
	assert.NotNil(t, testPkg.Scope().Lookup("InternalTestSymbol"))
	assert.NotNil(t, testPkg.Scope().Lookup("TestInternal"))

	// External _test package resolves with its test symbols.
	require.Contains(t, resp, "example.com/testmod/pkg_test")
	assert.Equal(t, "pkg_test", resp["example.com/testmod/pkg_test"].Name)
	extTestPkg := importFromResp(t, resp, "example.com/testmod/pkg_test")
	assert.NotNil(t, extTestPkg.Scope().Lookup("ExternalTestSymbol"))
	assert.NotNil(t, extTestPkg.Scope().Lookup("TestExternal"))

	// Dependency resolves to its ordinary package, not its own test variant.
	require.Contains(t, resp, "example.com/testmod/dep")
	assert.Equal(t, "dep", resp["example.com/testmod/dep"].Name)
	depPkg := importFromResp(t, resp, "example.com/testmod/dep")
	assert.NotNil(t, depPkg.Scope().Lookup("DepValue"))
	assert.Nil(t, depPkg.Scope().Lookup("DepTestOnlySymbol"))

	// Missing patterns outside the tested package closure load as ordinary packages.
	require.Contains(t, resp, "example.com/testmod/other")
	assert.Equal(t, "other", resp["example.com/testmod/other"].Name)
	otherPkg := importFromResp(t, resp, "example.com/testmod/other")
	assert.NotNil(t, otherPkg.Scope().Lookup("OtherSymbol"))

	// Ordinary requests stay isolated from the test variant cache.
	ordinaryResp, err := client.Request(ctx, conn, pkgs.NewExportDataRequest(
		modDir,
		[]string{"example.com/testmod/pkg"},
		"",
	))
	require.NoError(t, err)
	ordinaryPkg := importFromResp(t, ordinaryResp, "example.com/testmod/pkg")
	assert.NotNil(t, ordinaryPkg.Scope().Lookup("ProdSymbol"))
	assert.Nil(t, ordinaryPkg.Scope().Lookup("InternalTestSymbol"))
}
