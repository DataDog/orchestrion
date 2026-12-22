// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"encoding/json"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/DataDog/orchestrion/internal/toolexec/archive"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func TestIsCaptureMainPackage(t *testing.T) {
	t.Setenv(envVarCaptureMainPkg, "zz_orchestrion_resolve_12345678")

	assert.True(t, IsCaptureMainPackage("zz_orchestrion_resolve_12345678"))
	assert.True(t, IsCaptureMainPackage("example.com/mod/zz_orchestrion_resolve_12345678"))
	assert.False(t, IsCaptureMainPackage("example.com/mod/other"))
	assert.False(t, IsCaptureMainPackage("example.com/mod/prefix_zz_orchestrion_resolve_12345678"))

	t.Setenv(envVarCaptureMainPkg, "main")
	assert.False(t, IsCaptureMainPackage("main"))

	t.Setenv(envVarCaptureMainPkg, "")
	assert.False(t, IsCaptureMainPackage("zz_orchestrion_resolve_12345678"))
}

func TestRewriteCaptureCoverArgs(t *testing.T) {
	const mainPkg = "zz_orchestrion_resolve_abcdef01"
	const actual = "/tmp/capture/main.go"
	t.Setenv(envVarCaptureMainPkg, mainPkg)
	t.Setenv(envVarCaptureMainFile, actual)

	t.Run("prefixed-path", func(t *testing.T) {
		orig := []string{
			"/usr/local/go/pkg/tool/darwin_arm64/cover",
			"-mode", "regonly",
			"-o", "/tmp/work/main.cover.go",
			filepath.Join("/repo", mainPkg, "main.go"),
		}
		got := RewriteCaptureCoverArgs("example.com/mod/"+mainPkg, orig)
		assert.Equal(t, actual, got[5])
		assert.NotEqual(t, actual, orig[5], "must not mutate original slice")
	})

	t.Run("bare-relative-path", func(t *testing.T) {
		orig := []string{
			"/usr/local/go/pkg/tool/darwin_arm64/cover",
			"-mode", "regonly",
			filepath.Join(mainPkg, "main.go"),
		}
		got := RewriteCaptureCoverArgs(mainPkg, orig)
		assert.Equal(t, actual, got[3])
	})

	t.Run("non-cover-tool", func(t *testing.T) {
		orig := []string{
			"/usr/local/go/pkg/tool/darwin_arm64/compile",
			filepath.Join(mainPkg, "main.go"),
		}
		got := RewriteCaptureCoverArgs(mainPkg, orig)
		assert.Equal(t, orig, got)
	})

	t.Run("non-capture-package", func(t *testing.T) {
		orig := []string{
			"/usr/local/go/pkg/tool/darwin_arm64/cover",
			filepath.Join(mainPkg, "main.go"),
		}
		got := RewriteCaptureCoverArgs("example.com/mod/other", orig)
		assert.Equal(t, orig, got)
	})
}

func TestStripCaptureConflictingFlags(t *testing.T) {
	in := []string{
		"-race",
		"-o", "out.bin",
		"-o=other.bin",
		"--o", "double.bin",
		"--o=double2.bin",
		"-tags=foo",
		"-ldflags", "-s -w",
		"-ldflags=-X=a=b",
		"--ldflags", "-extldflags=-static",
		"--ldflags=-s",
		"-buildvcs",
		"-cover",
		"-buildvcs=true",
		"--buildvcs",
		"-trimpath",
		"--buildvcs=auto",
	}
	got := stripCaptureConflictingFlags(in)
	assert.Equal(t, []string{"-race", "-tags=foo", "-cover", "-trimpath"}, got)
}

func TestInternalParentDir(t *testing.T) {
	t.Run("non-internal", func(t *testing.T) {
		_, restricted, err := internalParentDir("example.com/mod/pkg", nil)
		require.NoError(t, err)
		assert.False(t, restricted)
	})

	t.Run("vendor-segment", func(t *testing.T) {
		_, restricted, err := internalParentDir("vendor/golang.org/x/net/http/httpguts", nil)
		require.Error(t, err)
		assert.False(t, restricted)
	})

	t.Run("internal-package", func(t *testing.T) {
		pkgDir := filepath.Join("/repo", "sub", "internal", "foo", "bar")
		pkg := &packages.Package{
			PkgPath: "example.com/mod/sub/internal/foo/bar",
			GoFiles: []string{filepath.Join(pkgDir, "bar.go")},
		}
		parent, restricted, err := internalParentDir(pkg.PkgPath, pkg)
		require.NoError(t, err)
		assert.True(t, restricted)
		assert.Equal(t, "example.com/mod/sub", parent.importPath)
		assert.Equal(t, filepath.Join("/repo", "sub"), parent.dir)
	})

	t.Run("nested-internal", func(t *testing.T) {
		pkgDir := filepath.Join("/repo", "internal", "a", "internal", "b")
		pkg := &packages.Package{
			PkgPath: "example.com/mod/internal/a/internal/b",
			GoFiles: []string{filepath.Join(pkgDir, "b.go")},
		}
		parent, restricted, err := internalParentDir(pkg.PkgPath, pkg)
		require.NoError(t, err)
		assert.True(t, restricted)
		assert.Equal(t, "example.com/mod/internal/a", parent.importPath)
		assert.Equal(t, filepath.Join("/repo", "internal", "a"), parent.dir)
	})

	t.Run("top-level-internal", func(t *testing.T) {
		_, _, err := internalParentDir("internal/foo", nil)
		require.Error(t, err)
	})

	t.Run("missing-source-dir", func(t *testing.T) {
		_, _, err := internalParentDir("example.com/mod/internal/foo", &packages.Package{})
		require.Error(t, err)
	})
}

func TestClosureContainsAndRestrictedSegments(t *testing.T) {
	leaf := &packages.Package{ID: "runtime/coverage", PkgPath: "runtime/coverage"}
	mid := &packages.Package{
		ID:      "example.com/mid",
		PkgPath: "example.com/mid",
		Imports: map[string]*packages.Package{"runtime/coverage": leaf},
	}
	root := &packages.Package{
		ID:      "example.com/root",
		PkgPath: "example.com/root",
		Imports: map[string]*packages.Package{"example.com/mid": mid},
	}

	assert.True(t, closureContains(root, "runtime/coverage"))
	assert.True(t, closureContains(root, "example.com/root"))
	assert.False(t, closureContains(root, "os"))

	assert.True(t, hasRestrictedSegment("example.com/internal/foo"))
	assert.True(t, hasRestrictedSegment("example.com/vendor/foo"))
	assert.False(t, hasRestrictedSegment("example.com/myinternal/foo"))
}

func TestStripCaptureCoverageFlags(t *testing.T) {
	in := []string{
		"-race",
		"-cover",
		"--cover=true",
		"-covermode=atomic",
		"--covermode", "count",
		"-coverpkg=./...",
		"--coverpkg", "example.com/a,example.com/b",
		"-tags=foo",
	}
	assert.Equal(t, []string{"-race", "-tags=foo"}, stripCaptureCoverageFlags(in))
}

func TestClosureMatchesCoverage(t *testing.T) {
	repoDir := t.TempDir()
	otherDir := t.TempDir()

	modPkg := &packages.Package{
		ID:      "example.com/mod/sub",
		PkgPath: "example.com/mod/sub",
		GoFiles: []string{filepath.Join(repoDir, "sub", "sub.go")},
	}
	extDep := &packages.Package{
		ID:      "github.com/other/dep",
		PkgPath: "github.com/other/dep",
		GoFiles: []string{filepath.Join(otherDir, "dep", "dep.go")},
	}
	extRoot := &packages.Package{
		ID:      "github.com/other/root",
		PkgPath: "github.com/other/root",
		GoFiles: []string{filepath.Join(otherDir, "root", "root.go")},
		Imports: map[string]*packages.Package{"github.com/other/dep": extDep},
	}

	// No -coverpkg: conservatively covered.
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover"}, extRoot))
	// Reserved patterns: conservatively covered.
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=all"}, extRoot))
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=std"}, extRoot))
	// Exact import path.
	assert.False(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=example.com/mod/sub"}, extRoot))
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=github.com/other/dep"}, extRoot))
	// Prefix wildcard.
	assert.False(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=example.com/mod/..."}, extRoot))
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=github.com/other/..."}, extRoot))
	// Relative directory patterns.
	assert.False(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=./..."}, extRoot))
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=./..."}, modPkg))
	assert.False(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=."}, modPkg))
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=./sub"}, modPkg))
	// Comma-separated list with one match.
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=example.com/mod/...,github.com/other/dep"}, extRoot))
	// Parent-relative pattern: conservatively covered.
	assert.True(t, closureMatchesCoverage(repoDir, []string{"-cover", "-coverpkg=../..."}, extRoot))
}

func TestCaptureLinkImportCfgAndToolArgs(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	pkgWorkDir := filepath.Join(workDir, "b001")
	require.NoError(t, os.MkdirAll(pkgWorkDir, 0o755))

	workArchive := filepath.Join(pkgWorkDir, "_pkg_.a")
	require.NoError(t, os.WriteFile(workArchive, []byte("work-archive-bytes"), 0o644))

	cacheDir := filepath.Join(tmp, "cache with space")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	cacheArchive := filepath.Join(cacheDir, "cached.a")
	require.NoError(t, os.WriteFile(cacheArchive, []byte("cache-archive-bytes"), 0o644))

	importCfgPath := filepath.Join(pkgWorkDir, "importcfg.link")
	importCfgContent := "# comment\n" +
		"packagefile example.com/work=" + workArchive + "\n" +
		"packagefile example.com/cached=" + cacheArchive + "\n"
	require.NoError(t, os.WriteFile(importCfgPath, []byte(importCfgContent), 0o644))

	captureDir := filepath.Join(tmp, "capture")
	require.NoError(t, os.MkdirAll(captureDir, 0o755))
	capturePath := filepath.Join(captureDir, "importcfg.json")

	t.Run("captures-and-persists-work-archives", func(t *testing.T) {
		require.NoError(t, CaptureLinkImportCfg(context.Background(), importCfgPath, workDir, capturePath))

		raw, err := os.ReadFile(capturePath)
		require.NoError(t, err)
		var captured map[string]string
		require.NoError(t, json.Unmarshal(raw, &captured))

		// Cached archive stays at its original path.
		assert.Equal(t, cacheArchive, captured["example.com/cached"])

		// $WORK-local archive is copied under captureDir/archives.
		persisted := captured["example.com/work"]
		assert.NotEqual(t, workArchive, persisted)
		assert.Equal(t, filepath.Join(captureDir, captureArchivesSubdir), filepath.Dir(persisted))
		data, err := os.ReadFile(persisted)
		require.NoError(t, err)
		assert.Equal(t, "work-archive-bytes", string(data))
	})
}

func TestGCArchiveCodegen(t *testing.T) {
	cases := []struct {
		mode   string
		goos   string
		goarch string
		want   string
	}{
		{mode: "shared", goos: "linux", goarch: "amd64", want: "-dynlink"},
		{mode: "plugin", goos: "darwin", goarch: "arm64", want: "-dynlink"},
		{mode: "c-shared", goos: "linux", goarch: "amd64", want: "-shared"},
		{mode: "c-shared", goos: "darwin", goarch: "arm64", want: ""},
		{mode: "c-archive", goos: "darwin", goarch: "arm64", want: "-shared"},
		{mode: "c-archive", goos: "darwin", goarch: "amd64", want: ""},
		{mode: "c-archive", goos: "linux", goarch: "amd64", want: "-shared"},
		{mode: "exe", goos: "linux", goarch: "amd64", want: ""},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, gcArchiveCodegen(tc.mode, tc.goos, tc.goarch), "%s/%s/%s", tc.mode, tc.goos, tc.goarch)
	}
}

func TestBuildAndCaptureArchivesRelativePattern(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, contents string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	writeFile("go.mod", "module example.com/relcapture\n\ngo 1.25\n")
	writeFile("dep/dep.go", "package dep\n\nimport \"runtime\"\n\nfunc Value() int { return len(runtime.GOOS) + 7 }\n")
	writeFile("root.go", "package relcapture\n\nimport \"example.com/relcapture/dep\"\n\nfunc Value() int { return dep.Value() }\n")
	t.Setenv("GOFLAGS", "")

	cfg := packages.Config{
		Context: context.Background(),
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedDeps | packages.NeedModule,
		Dir:     dir,
		Env:     os.Environ(),
	}
	loaded, err := packages.Load(&cfg, ".")
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.NoError(t, packageErrors(loaded))

	check := func(t *testing.T, captured map[string]string) {
		t.Helper()
		assert.FileExists(t, captured["example.com/relcapture"])
		assert.FileExists(t, captured["example.com/relcapture/dep"])

		assignCapturedExportFiles(loaded, captured)
		assert.Equal(t, captured["example.com/relcapture"], loaded[0].ExportFile)
		assert.Equal(t, captured["example.com/relcapture/dep"], loaded[0].Imports["example.com/relcapture/dep"].ExportFile)
	}

	t.Run("library", func(t *testing.T) {
		captured, err := buildAndCaptureLibraryArchives(t.Context(), cfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)
		check(t, captured)
	})

	t.Run("archive-mode", func(t *testing.T) {
		archiveCfg := cfg
		archiveCfg.BuildFlags = []string{"-buildmode=archive"}
		captured, err := buildAndCaptureOrdinaryArchives(t.Context(), archiveCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)
		check(t, captured)
	})

	t.Run("compiler-flag-scope", func(t *testing.T) {
		plain, err := buildAndCaptureLibraryArchives(t.Context(), cfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)

		scopedCfg := cfg
		scopedCfg.Env = append(append([]string(nil), cfg.Env...), "GOFLAGS=-gcflags=-l")
		scopedCfg.BuildFlags = []string{"--gcflags", "-N -l"}
		captured, err := buildAndCaptureLibraryArchives(t.Context(), scopedCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)

		fingerprint := func(path string) string {
			t.Helper()
			value, err := archive.Fingerprint(path)
			require.NoError(t, err)
			return value
		}
		assert.Equal(t, fingerprint(plain["example.com/relcapture/dep"]), fingerprint(captured["example.com/relcapture/dep"]))
		assert.NotEqual(t, fingerprint(plain["example.com/relcapture"]), fingerprint(captured["example.com/relcapture"]))
	})

	t.Run("synthetic-main-compiler-flag-scope", func(t *testing.T) {
		tool, err := os.Executable()
		require.NoError(t, err)
		linkCfg := cfg
		linkCfg.BuildFlags = []string{"-toolexec=" + strconv.Quote(tool) + " toolexec"}
		plain, err := buildAndCaptureOrdinaryArchives(t.Context(), linkCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)

		scopedCfg := linkCfg
		scopedCfg.BuildFlags = append(slices.Clone(linkCfg.BuildFlags), "-gcflags=-l")
		expected, err := buildAndCaptureLibraryArchives(t.Context(), scopedCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)

		fingerprint := func(t *testing.T, path string) string {
			t.Helper()
			value, err := archive.Fingerprint(path)
			require.NoError(t, err)
			return value
		}
		const rootPath, depPath = "example.com/relcapture", "example.com/relcapture/dep"
		require.NotEqual(t, fingerprint(t, plain[rootPath]), fingerprint(t, expected[rootPath]))
		check := func(t *testing.T, config packages.Config) {
			t.Helper()
			captured, err := buildAndCaptureOrdinaryArchives(t.Context(), config, ".", loaded[0], t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, fingerprint(t, expected[rootPath]), fingerprint(t, captured[rootPath]))
			assert.Equal(t, fingerprint(t, plain[depPath]), fingerprint(t, captured[depPath]))
		}
		t.Run("command-line", func(t *testing.T) {
			check(t, scopedCfg)
		})
		t.Run("GOFLAGS", func(t *testing.T) {
			envCfg := linkCfg
			envCfg.Env = append(slices.Clone(linkCfg.Env), "GOFLAGS=-gcflags=-l")
			check(t, envCfg)
		})
	})

	t.Run("c-shared-coverage", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("test covers darwin and linux code generation")
		}
		sharedCfg := cfg
		sharedCfg.BuildFlags = []string{"-buildmode=c-shared", "-cover"}
		captured, err := buildAndCaptureOrdinaryArchives(t.Context(), sharedCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)
		check(t, captured)
	})

	t.Run("c-archive-fingerprints", func(t *testing.T) {
		if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || (runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64") {
			t.Skip("test covers c-archive on darwin and linux arm64 and amd64")
		}
		if !build.Default.CgoEnabled {
			t.Skip("c-archive link capture needs cgo")
		}
		tool, err := os.Executable()
		require.NoError(t, err)
		cArchiveCfg := cfg
		cArchiveCfg.BuildFlags = []string{"-buildmode=c-archive", "-toolexec=" + strconv.Quote(tool) + " toolexec"}
		linked, err := buildAndCaptureOrdinaryArchives(t.Context(), cArchiveCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)
		direct, err := buildAndCaptureLibraryArchives(t.Context(), cArchiveCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)
		for _, path := range []string{"example.com/relcapture", "example.com/relcapture/dep"} {
			want, err := archive.Fingerprint(linked[path])
			require.NoError(t, err)
			got, err := archive.Fingerprint(direct[path])
			require.NoError(t, err)
			assert.Equal(t, want, got, path)
		}
	})

	t.Run("uncovered-coverpkg-strips-coverage", func(t *testing.T) {
		tool, err := os.Executable()
		require.NoError(t, err)
		linkCfg := cfg
		linkCfg.BuildFlags = []string{"-toolexec=" + strconv.Quote(tool) + " toolexec"}
		plain, err := buildAndCaptureOrdinaryArchives(t.Context(), linkCfg, ".", loaded[0], t.TempDir())
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			cfg  packages.Config
		}{
			{
				name: "command-line",
				cfg: packages.Config{
					Context:    t.Context(),
					Dir:        dir,
					Env:        os.Environ(),
					BuildFlags: []string{"-cover", "-coverpkg=example.com/other", "-toolexec=" + strconv.Quote(tool) + " toolexec"},
				},
			},
			{
				name: "GOFLAGS",
				cfg: packages.Config{
					Context:    t.Context(),
					Dir:        dir,
					Env:        append(slices.Clone(os.Environ()), "GOFLAGS=-cover -coverpkg=example.com/other"),
					BuildFlags: []string{"-toolexec=" + strconv.Quote(tool) + " toolexec"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				captured, err := buildAndCaptureOrdinaryArchives(t.Context(), tc.cfg, ".", loaded[0], t.TempDir())
				require.NoError(t, err)
				for _, path := range []string{"example.com/relcapture", "example.com/relcapture/dep"} {
					want, err := archive.Fingerprint(plain[path])
					require.NoError(t, err)
					got, err := archive.Fingerprint(captured[path])
					require.NoError(t, err)
					assert.Equal(t, want, got, path)
				}
			})
		}
	})

	t.Run("runtime-free-closure-skips-synthetic-main", func(t *testing.T) {
		writeFile("leaf/leaf.go", "package leaf\n\nfunc Value() int { return 1 }\n")
		leafLoaded, err := packages.Load(&cfg, "./leaf")
		require.NoError(t, err)
		require.Len(t, leafLoaded, 1)
		require.NoError(t, packageErrors(leafLoaded))
		require.False(t, closureContains(leafLoaded[0], "runtime"))

		// Without -toolexec, runCaptureCommand would fail because no link hook
		// writes importcfg.json. Succeeding here proves direct archive capture ran.
		captured, err := buildAndCaptureOrdinaryArchives(t.Context(), cfg, "./leaf", leafLoaded[0], t.TempDir())
		require.NoError(t, err)
		require.NotEmpty(t, captured["example.com/relcapture/leaf"])
		assert.FileExists(t, captured["example.com/relcapture/leaf"])
	})

	t.Run("direct-archive-preserves-unscoped-coverage", func(t *testing.T) {
		writeFile("withfmt/withfmt.go", "package withfmt\n\nimport (\n\t\"fmt\"\n\t\"example.com/relcapture/dep\"\n)\n\nfunc Show() string { return fmt.Sprint(dep.Value()) }\n")
		fmtLoaded, err := packages.Load(&cfg, "./withfmt")
		require.NoError(t, err)
		require.Len(t, fmtLoaded, 1)
		require.NoError(t, packageErrors(fmtLoaded))

		plain, err := buildAndCaptureLibraryArchives(t.Context(), cfg, "example.com/relcapture/withfmt", fmtLoaded[0], t.TempDir())
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			cfg  packages.Config
		}{
			{
				name: "command-line",
				cfg: packages.Config{
					Context:    t.Context(),
					Dir:        dir,
					Env:        os.Environ(),
					BuildFlags: []string{"-cover"},
				},
			},
			{
				name: "GOFLAGS",
				cfg: packages.Config{
					Context: t.Context(),
					Dir:     dir,
					Env:     append(slices.Clone(os.Environ()), "GOFLAGS=-cover"),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				captured, err := buildAndCaptureOrdinaryArchives(t.Context(), tc.cfg, "./withfmt", fmtLoaded[0], t.TempDir())
				require.NoError(t, err)

				fp := func(path string) string {
					t.Helper()
					v, err := archive.Fingerprint(path)
					require.NoError(t, err)
					return v
				}
				// External stdlib dependency fmt must stay uncovered.
				assert.Equal(t, fp(plain["fmt"]), fp(captured["fmt"]))
				// Main-module target and main-module dependency must be covered.
				assert.NotEqual(t, fp(plain["example.com/relcapture/withfmt"]), fp(captured["example.com/relcapture/withfmt"]))
				assert.NotEqual(t, fp(plain["example.com/relcapture/dep"]), fp(captured["example.com/relcapture/dep"]))
			})
		}
	})

	t.Run("stdlib-internal-fallback", func(t *testing.T) {
		tool, err := os.Executable()
		require.NoError(t, err)
		intCfg := cfg
		intCfg.BuildFlags = []string{"-toolexec=" + strconv.Quote(tool) + " toolexec"}
		intLoaded, err := packages.Load(&intCfg, "internal/reflectlite")
		require.NoError(t, err)
		require.Len(t, intLoaded, 1)
		require.NoError(t, packageErrors(intLoaded))
		require.True(t, closureContains(intLoaded[0], "runtime"))

		captured, err := buildAndCaptureOrdinaryArchives(t.Context(), intCfg, "internal/reflectlite", intLoaded[0], t.TempDir())
		require.NoError(t, err)
		require.NotEmpty(t, captured["internal/reflectlite"])
		_, err = os.Stat(captured["internal/reflectlite"])
		require.NoError(t, err)
	})

	t.Run("main-package-root", func(t *testing.T) {
		writeFile("cmd/app/main.go", "package main\n\nimport _ \"example.com/relcapture/dep\"\n\nfunc main() {}\n")
		tool, err := os.Executable()
		require.NoError(t, err)
		mainCfg := cfg
		mainCfg.BuildFlags = []string{"-toolexec=" + strconv.Quote(tool) + " toolexec"}
		mainLoaded, err := packages.Load(&mainCfg, "./cmd/app")
		require.NoError(t, err)
		require.Len(t, mainLoaded, 1)
		require.NoError(t, packageErrors(mainLoaded))
		require.Equal(t, "main", mainLoaded[0].Name)

		captured, err := buildAndCaptureOrdinaryArchives(t.Context(), mainCfg, "./cmd/app", mainLoaded[0], t.TempDir())
		require.NoError(t, err)
		for _, path := range []string{"example.com/relcapture/cmd/app", "example.com/relcapture/dep"} {
			require.NotEmpty(t, captured[path], path)
			_, err := os.Stat(captured[path])
			require.NoError(t, err)
		}
	})
}
