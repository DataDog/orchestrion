// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package injector

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/DataDog/orchestrion/internal/injector/lineinfo"
	"github.com/DataDog/orchestrion/internal/toolexec/proxy"
	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteModifiedFileCompilerToolchainVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake compiler requires a POSIX shell")
	}
	for _, toolchain := range []string{"go1.26.11", "go1.27.4"} {
		t.Run(toolchain, func(t *testing.T) {
			root := t.TempDir()
			compiler := filepath.Join(root, "compile")
			script := "#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = -V=full ] || exit 42\necho 'compile version " + toolchain + "'\n"
			require.NoError(t, os.WriteFile(compiler, []byte(script), 0o700))
			cmd, err := proxy.ParseCommand(t.Context(), "example.com/p", []string{compiler, "-lang=go1.25"})
			require.NoError(t, err)
			compilerVersion, err := cmd.(*proxy.CompileCommand).ToolchainVersion(t.Context())
			require.NoError(t, err)
			require.Equal(t, toolchain, compilerVersion)

			filename := filepath.Join(root, "src", "input.go")
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, filename, "package p\nfunc f() {\n//line other.go:99\nprintln()\n}\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			fn := file.Decls[0].(*dst.FuncDecl)
			fn.Body.List = append([]dst.Stmt{&dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println")}}}, fn.Body.List...)
			inj := Injector{
				ImportPath: "example.com/p", ToolchainVersion: compilerVersion,
				restorerResolver: &lookupResolver{},
				ModifiedFile:     func(string) string { return filepath.Join(root, "build", "out.go") },
			}
			writtenAs, err := inj.writeModifiedFile(t.Context(), filename, dec, file)
			require.NoError(t, err)
			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, writtenAs, nil, parser.ParseComments)
			require.NoError(t, err)
			pos := outFile.Decls[0].(*ast.FuncDecl).Body.List[1].Pos()
			got := outFset.Position(pos)
			got.Filename = lineinfo.LiteralNamesOf(outFset, outFile, toolchain).NameAt(pos, got.Filename)
			wantName := filepath.Join(root, "src", "other.go")
			if toolchain == "go1.26.11" {
				wantName = "other.go"
			}
			assert.Equal(t, wantName, got.Filename)
			assert.Equal(t, 99, got.Line)
		})
	}
}
