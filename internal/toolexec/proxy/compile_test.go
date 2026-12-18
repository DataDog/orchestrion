// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package proxy

import (
	gocontext "context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/DataDog/orchestrion/internal/injector/aspect/context"
	"github.com/DataDog/orchestrion/internal/jobserver"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/stretchr/testify/require"
)

func TestParseCompile(t *testing.T) {
	work := t.TempDir()
	js, err := jobserver.New(gocontext.Background(), nil)
	require.NoError(t, err)
	defer js.Shutdown()
	t.Setenv(client.EnvVarJobserverURL, js.ClientURL())

	importCfgFile := filepath.Join(work, "b002", "importcfg")
	require.NoError(t, os.MkdirAll(filepath.Dir(importCfgFile), 0o755))
	require.NoError(t, os.WriteFile(importCfgFile, nil, 0o644))

	for name, tc := range map[string]struct {
		input   []string
		goFiles []string
		flags   compileFlagSet
	}{
		"version_print": {
			input: []string{"/path/compile", "-V=full"},
			flags: compileFlagSet{
				ShowVersion: true,
			},
		},
		"compile": {
			input:   []string{"/path/compile", "-o", work + "/b002/a.out", "-p", "mypackage", "-lang=go1.42", "-buildid", "123456", "-importcfg", importCfgFile, "/source/dir/main.go", "/source/dir/file1.go"},
			goFiles: []string{"/source/dir/main.go", "/source/dir/file1.go"},
			flags: compileFlagSet{
				BuildID:   "123456",
				Package:   "mypackage",
				ImportCfg: importCfgFile,
				Output:    work + "/b002/a.out",
				Lang:      "go1.42",
			},
		},
		"buildid": {
			input:   []string{"/path/compile", "-o", work + "/b019/_pkg_.a", "-trimpath", work + "=>", "-p", "internal/profilerecord", "-lang=go1.23", "-std", "-complete", "-buildid", "58eel3bXIltdLxQE0aV1/58eel3bXIltdLxQE0aV1", "-goversion", "go1.23.4", "-c=4", "-shared", "-nolocalimports", "-importcfg", importCfgFile, "-pack", "/go/src/internal/profilerecord/profilerecord.go"},
			goFiles: []string{"/go/src/internal/profilerecord/profilerecord.go"},
			flags: compileFlagSet{
				Package:   "internal/profilerecord",
				ImportCfg: importCfgFile,
				Output:    work + "/b019/_pkg_.a",
				Lang:      "go1.23",
				BuildID:   "58eel3bXIltdLxQE0aV1/58eel3bXIltdLxQE0aV1",
			},
		},
		"nats.go": {
			input:   []string{"/path/compile", "-o", work + "/b002/a.out", "-p", "github.com/nats-io/nats.go", "-complete", "/path/to/source/file.go"},
			goFiles: []string{"/path/to/source/file.go"},
			flags: compileFlagSet{
				Package: "github.com/nats-io/nats.go",
				Output:  work + "/b002/a.out",
			},
		},
		// Regression tests for tolerance of flags introduced by newer Go
		// toolchains but unknown to the generated flag set, such as the
		// `-exportfd` flag passed by cmd/go in Go 1.28 (golang/go#15734).
		"unknown_flag_equals_form": {
			input:   []string{"/path/compile", "-o", work + "/b002/a.out", "-p", "mypackage", "-buildid", "123456", "-exportfd=3", "-importcfg", importCfgFile, "/source/dir/main.go"},
			goFiles: []string{"/source/dir/main.go"},
			flags: compileFlagSet{
				BuildID:   "123456",
				Package:   "mypackage",
				ImportCfg: importCfgFile,
				Output:    work + "/b002/a.out",
			},
		},
		"unknown_flag_two_token_form": {
			// The value token of an unknown flag given in two-token form is
			// consumed (unless it looks like an input file), so it does not leak
			// into the positional file list.
			input:   []string{"/path/compile", "-o", work + "/b002/a.out", "-p", "mypackage", "-buildid", "123456", "-exportfd", "3", "-importcfg", importCfgFile, "/source/dir/main.go"},
			goFiles: []string{"/source/dir/main.go"},
			flags: compileFlagSet{
				BuildID:   "123456",
				Package:   "mypackage",
				ImportCfg: importCfgFile,
				Output:    work + "/b002/a.out",
			},
		},
		"unknown_valueless_flag_before_file": {
			// An unknown flag directly followed by what looks like an input file
			// is treated as value-less, so the file remains a positional argument.
			input:   []string{"/path/compile", "-o", work + "/b002/a.out", "-p", "mypackage", "-somefutureflag", "/source/dir/main.go", "/source/dir/file1.go"},
			goFiles: []string{"/source/dir/main.go", "/source/dir/file1.go"},
			flags: compileFlagSet{
				Package: "mypackage",
				Output:  work + "/b002/a.out",
			},
		},
	} {
		if tc.goFiles == nil {
			// Simplify comparisons, as goFiles always returns non-nil
			tc.goFiles = make([]string, 0)
		}

		t.Run(name, func(t *testing.T) {
			cmd, err := parseCompileCommand(gocontext.Background(), "github.com/DataDog/orchestrion.test/"+name, tc.input)
			require.NoError(t, err)
			// Unknown flags must be forwarded verbatim to the proxied tool.
			require.Equal(t, tc.input, cmd.Args())
			require.Equal(t, CommandTypeCompile, cmd.Type())
			require.Equal(t, tc.flags, cmd.Flags)
			require.Equal(t, tc.goFiles, cmd.GoFiles())
		})
	}
}

func TestTestMainIdentitySurvivesSourceRewrite(t *testing.T) {
	stage := t.TempDir()
	cmd := &CompileCommand{
		// Nested package loads may pass a cached _testmain.go outside the stage directory.
		Files: []string{filepath.Join(t.TempDir(), "_testmain.go")},
		Flags: compileFlagSet{Package: "main", ImportCfg: filepath.Join(stage, "importcfg")},
	}
	cmd.testMain = cmd.detectTestMain()
	require.True(t, cmd.TestMain())

	cmd.Files[0] = filepath.Join(stage, "orchestrion", "src", "main", "_testmain.go")
	require.True(t, cmd.TestMain())
}

func TestCoverInstrumentedTestMainIsTestMain(t *testing.T) {
	// Coverage-enabled builds run the generated `_testmain.go` through `go tool cover`, which renames
	// it to `_testmain.cover.go` and adds a `covervars.go` file to the compiler inputs.
	stage := t.TempDir()
	cmd := &CompileCommand{
		Files: []string{
			filepath.Join(stage, "covervars.go"),
			filepath.Join(stage, "_testmain.cover.go"),
		},
		Flags: compileFlagSet{Package: "main", ImportCfg: filepath.Join(stage, "importcfg")},
	}
	require.True(t, cmd.detectTestMain())
}

func TestCgoMainIsNotTestMain(t *testing.T) {
	stage := t.TempDir()
	cmd := &CompileCommand{
		Files: []string{
			filepath.Join(stage, "_cgo_gotypes.go"),
			filepath.Join(stage, "main.cgo1.go"),
			filepath.Join(stage, "_cgo_import.go"),
		},
		Flags: compileFlagSet{Package: "main", ImportCfg: filepath.Join(stage, "importcfg")},
	}
	require.False(t, cmd.detectTestMain())
}

func TestSetLang(t *testing.T) {
	work := t.TempDir()

	t.Run("-lang go1.13", func(t *testing.T) {
		cmd, err := parseCompileCommand(gocontext.Background(), "github.com/DataDog/orchestrion.test", []string{
			"/path/to/compile",
			"-o", work + "/b002/a.out",
			"-lang", "go1.13",
			"source/file.go",
		})
		require.NoError(t, err)
		require.Equal(t, "go1.13", cmd.Args()[4])

		require.NoError(t, cmd.SetLang(context.GoLangVersion{}))
		require.Equal(t, "go1.13", cmd.Args()[4])

		require.NoError(t, cmd.SetLang(context.MustParseGoLangVersion("go1.18")))
		require.Equal(t, "go1.18", cmd.Args()[4])
	})

	t.Run("-lang go1.23", func(t *testing.T) {
		cmd, err := parseCompileCommand(gocontext.Background(), "github.com/DataDog/orchestrion.test", []string{
			"/path/to/compile",
			"-o", work + "/b002/a.out",
			"-lang", "go1.23",
			"source/file.go",
		})
		require.NoError(t, err)
		require.Equal(t, "go1.23", cmd.Args()[4])

		require.NoError(t, cmd.SetLang(context.GoLangVersion{}))
		require.Equal(t, "go1.23", cmd.Args()[4])

		require.NoError(t, cmd.SetLang(context.MustParseGoLangVersion("go1.18")))
		require.Equal(t, "go1.23", cmd.Args()[4])
	})

	t.Run("-lang=go1.13", func(t *testing.T) {
		cmd, err := parseCompileCommand(gocontext.Background(), "github.com/DataDog/orchestrion.test", []string{
			"/path/to/compile",
			"-o", work + "/b002/a.out",
			"-lang=go1.13",
			"source/file.go",
		})
		require.NoError(t, err)

		require.NoError(t, cmd.SetLang(context.GoLangVersion{}))
		require.Equal(t, "-lang=go1.13", cmd.Args()[3])

		require.NoError(t, cmd.SetLang(context.MustParseGoLangVersion("go1.18")))
		require.Equal(t, "-lang=go1.18", cmd.Args()[3])
	})

	t.Run("no -lang flag", func(t *testing.T) {
		args := []string{
			"/path/to/compile",
			"-o", work + "/b002/a.out",
			"source/file.go",
		}

		cmd, err := parseCompileCommand(gocontext.Background(), "github.com/DataDog/orchestrion.test", args)
		require.NoError(t, err)

		require.NoError(t, cmd.SetLang(context.GoLangVersion{}))
		require.Equal(t, args, cmd.Args())

		require.NoError(t, cmd.SetLang(context.MustParseGoLangVersion("go1.18")))
		require.Equal(t, args, cmd.Args())
	})
}

func TestCompileCommandToolchainVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake compiler requires a POSIX shell")
	}
	for _, tc := range []struct {
		name   string
		output string
		want   string
		fail   bool
	}{
		{name: "Go 1.26", output: "compile version go1.26.11", want: "go1.26.11"},
		{name: "Go 1.27", output: "compile version go1.27.4", want: "go1.27.4"},
		{name: "development", output: "compile version devel go1.28-abcdef buildID=123", want: "go1.28-abcdef"},
		{name: "development without version", output: "compile version devel +abc1234 buildID=123", want: "devel"},
		{name: "malformed", output: "compile version unknown"},
		{name: "command failure", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiler := filepath.Join(t.TempDir(), "compile")
			script := "#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = -V=full ] || exit 42\n"
			if tc.fail {
				script += "exit 1\n"
			} else {
				script += "echo '" + tc.output + "'\n"
			}
			require.NoError(t, os.WriteFile(compiler, []byte(script), 0o700))
			cmd := CompileCommand{command: NewCommand([]string{compiler, "-lang=go1.25", "input.go"})}
			got, err := cmd.ToolchainVersion(t.Context())
			if tc.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestCompileCommandObjDirAndLinkObj(t *testing.T) {
	t.Run("prefers importcfg dir over output dir", func(t *testing.T) {
		var flags compileFlagSet
		pos, err := flags.parse([]string{
			"-o", "/work/export/b002.a",
			"-linkobj", "/work/b002/_go_.o",
			"-importcfg", "/work/b002/importcfg",
			"a.go",
		})
		require.NoError(t, err)
		require.Equal(t, []string{"a.go"}, pos)
		require.Equal(t, "/work/export/b002.a", flags.Output)
		require.Equal(t, "/work/b002/_go_.o", flags.LinkObj)
		cmd := CompileCommand{Flags: flags}
		require.Equal(t, "/work/b002", cmd.ObjDir())
	})

	t.Run("falls back to output dir when importcfg is empty", func(t *testing.T) {
		cmd := CompileCommand{Flags: compileFlagSet{Output: "/work/b002/_pkg_.a"}}
		require.Equal(t, "/work/b002", cmd.ObjDir())
	})
}
