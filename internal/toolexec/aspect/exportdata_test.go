// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package aspect

import (
	"go/importer"
	"go/token"
	"os"
	"runtime"
	"testing"

	"github.com/DataDog/orchestrion/internal/jobserver"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsesGo128ExportFormat(t *testing.T) {
	assert.False(t, usesGo128ExportFormat(""))
	assert.False(t, usesGo128ExportFormat("go1.26.11"))
	assert.False(t, usesGo128ExportFormat("go1.27.5"))
	assert.True(t, usesGo128ExportFormat("go1.28rc1"))
	assert.True(t, usesGo128ExportFormat("go1.28.0"))
	assert.True(t, usesGo128ExportFormat("go1.29"))
	assert.True(t, usesGo128ExportFormat("devel"))
}

func TestExportDataLookupForTest(t *testing.T) {
	cases := []struct {
		name               string
		toolexecImportPath string
		isTestMain         bool
		wantForTest        string
	}{
		{
			name:               "ordinary package",
			toolexecImportPath: "example.com/pkg",
			wantForTest:        "",
		},
		{
			name:               "in-package test variant",
			toolexecImportPath: "example.com/pkg [example.com/pkg.test]",
			wantForTest:        "example.com/pkg",
		},
		{
			name:               "external test package",
			toolexecImportPath: "example.com/pkg_test [example.com/pkg.test]",
			wantForTest:        "example.com/pkg",
		},
		{
			name:               "dependency test variant",
			toolexecImportPath: "example.com/dep [example.com/pkg.test]",
			wantForTest:        "example.com/pkg",
		},
		{
			name:               "generated test main",
			toolexecImportPath: "example.com/pkg.test",
			isTestMain:         true,
			wantForTest:        "example.com/pkg",
		},
		{
			name:               "ordinary package with .test suffix",
			toolexecImportPath: "example.com/pkg.test",
			isTestMain:         false,
			wantForTest:        "",
		},
		{
			name:               "non-test PGO variant",
			toolexecImportPath: "example.com/pkg [example.com/cmd/app]",
			wantForTest:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := NewWeaver(tc.toolexecImportPath)
			lookup := newExportDataLookup(t.Context(), nil, "", w, tc.isTestMain, importcfg.ImportConfig{})
			assert.Equal(t, tc.wantForTest, lookup.forTest)
		})
	}
}

func TestExportDataLookupImportMap(t *testing.T) {
	ctx := t.Context()
	server, err := jobserver.New(ctx, nil)
	require.NoError(t, err)
	defer server.Shutdown()

	conn, err := server.Connect()
	require.NoError(t, err)
	defer conn.Close()

	dir, err := os.Getwd()
	require.NoError(t, err)

	imports := importcfg.ImportConfig{
		ImportMap: map[string]string{
			"vendored/fmt":     "fmt",
			"vendored/missing": "nonexistent.example/missing/pkg",
		},
		PackageFile: map[string]string{
			"fmt": "/unused/fmt.a",
		},
	}

	lookup := newExportDataLookup(ctx, conn, dir, NewWeaver("example.com/pkg"), false, imports)

	// ImportMap remaps the import path before lookup and uses the prefetched entry.
	name, err := lookup.PackageName("vendored/fmt")
	require.NoError(t, err)
	assert.Equal(t, "fmt", name)

	imp := importer.ForCompiler(token.NewFileSet(), runtime.Compiler, lookup.Lookup)
	pkg, err := imp.Import("vendored/fmt")
	require.NoError(t, err)
	assert.Equal(t, "fmt", pkg.Name())
	assert.NotNil(t, pkg.Scope().Lookup("Println"))

	// Unprefetched packages resolve on demand.
	stringsName, err := lookup.PackageName("strings")
	require.NoError(t, err)
	assert.Equal(t, "strings", stringsName)

	// Missing remapped packages report both the original and canonical paths.
	_, err = lookup.PackageName("vendored/missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `mapped from "vendored/missing"`)
}
