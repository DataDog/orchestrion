// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"go/importer"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/DataDog/orchestrion/internal/goflags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportLoadPatterns(t *testing.T) {
	files := []string{"/src/sample.go", "/src/sample_test.go"}

	got, err := exportLoadPatterns(commandLineArguments, []string{commandLineArguments}, files)
	require.NoError(t, err)
	assert.Equal(t, files, got)

	_, err = exportLoadPatterns(commandLineArguments, []string{commandLineArguments}, nil)
	require.Error(t, err)

	got, err = exportLoadPatterns("", []string{"fmt", commandLineArguments, commandLineArguments + "_test"}, files)
	require.NoError(t, err)
	assert.Equal(t, []string{"fmt"}, got)

	got, err = exportLoadPatterns("example.com/pkg", []string{"fmt"}, files)
	require.NoError(t, err)
	assert.Equal(t, []string{"fmt", "example.com/pkg"}, got)
}

func TestLoadExportDataCommandLineArguments(t *testing.T) {
	modDir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.com/m\n\ngo 1.24\n",
		"sample.go":      "package sample\n\nfunc Prod() int { return 1 }\n",
		"sample_test.go": "package sample\n\nimport \"testing\"\n\nfunc InternalTestSymbol() int { return 2 }\n\nfunc TestIn(t *testing.T) {}\n",
		"x_test.go":      "package sample_test\n\nimport \"testing\"\n\nfunc ExternalTestSymbol() int { return 3 }\n\nfunc TestX(t *testing.T) {}\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644))
	}

	goFlags := goflags.CommandFlags{
		GoFiles: []string{
			filepath.Join(modDir, "sample.go"),
			filepath.Join(modDir, "sample_test.go"),
			filepath.Join(modDir, "x_test.go"),
		},
	}

	resp, err := loadExportDataWithFlags(t.Context(), exportLoad{
		dir:      modDir,
		env:      canonicalizeExportEnv(nil),
		forTest:  commandLineArguments,
		patterns: []string{commandLineArguments},
	}, goFlags)
	require.NoError(t, err)

	imp := importer.ForCompiler(token.NewFileSet(), runtime.Compiler, func(path string) (io.ReadCloser, error) {
		entry, found := resp[path]
		if !found {
			return nil, os.ErrNotExist
		}
		return os.Open(entry.ExportFile)
	})

	require.Contains(t, resp, commandLineArguments)
	assert.Equal(t, "sample", resp[commandLineArguments].Name)
	pkg, err := imp.Import(commandLineArguments)
	require.NoError(t, err)
	assert.NotNil(t, pkg.Scope().Lookup("Prod"))
	assert.NotNil(t, pkg.Scope().Lookup("InternalTestSymbol"))

	require.Contains(t, resp, commandLineArguments+"_test")
	assert.Equal(t, "sample_test", resp[commandLineArguments+"_test"].Name)
	xpkg, err := imp.Import(commandLineArguments + "_test")
	require.NoError(t, err)
	assert.NotNil(t, xpkg.Scope().Lookup("ExternalTestSymbol"))
}
