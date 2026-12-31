// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func TestResolveRequestTestVariantHash(t *testing.T) {
	ordinary := ResolveRequest{
		Dir:     "/module",
		Env:     []string{"B=2", "PWD=/first", "TOOLEXEC_IMPORTPATH=first.test", envVarParentID + "=first-parent", "A=1"},
		Pattern: "example.com/linkdep",
		TempDir: "/work/tmp",
	}
	variant := ResolveRequest{
		Dir:            "/module",
		Env:            []string{"A=1", envVarParentID + "=second-parent", "TOOLEXEC_IMPORTPATH=second.test", "PWD=/second", "B=2"},
		Pattern:        "example.com/linkdep",
		TempDir:        "/work/tmp",
		TestVariantFor: "example.com/subject",
	}

	ordinaryHash, err := ordinary.hash()
	require.NoError(t, err)
	variantHash, err := variant.hash()
	require.NoError(t, err)
	assert.NotEqual(t, ordinaryHash, variantHash)

	marked := variant
	marked.Env = append(append([]string(nil), variant.Env...), envVarResolvingTestVariants+"=1")
	marked.canonical = false
	markedHash, err := marked.hash()
	require.NoError(t, err)
	assert.Equal(t, variantHash, markedHash)

	variant.Env = append(variant.Env, "VARIANT_AFFECTING=value")
	variant.canonical = false
	changedHash, err := variant.hash()
	require.NoError(t, err)
	assert.NotEqual(t, variantHash, changedHash)
}

func TestResolveRequestReverseVariantSpanTag(t *testing.T) {
	tags := make(map[string]any)
	ResolveRequest{
		Dir:                "/module",
		Pattern:            "example.com/root",
		TestVariantFor:     "example.com/subject",
		ReverseTestVariant: true,
	}.ForeachSpanTag(func(key string, value any) {
		tags[key] = value
	})
	assert.Equal(t, true, tags["request.reverse-test-variant"])
}

func TestResolveRequestReverseVariantHash(t *testing.T) {
	first := ResolveRequest{
		Dir:     "/module",
		Env:     []string{envVarReverseVariant + "=/tmp/first.json", envVarReverseVariantFlavor + "=flavor"},
		Pattern: "example.com/dependency",
	}
	second := ResolveRequest{
		Dir:     "/module",
		Env:     []string{envVarReverseVariant + "=/tmp/second.json", envVarReverseVariantFlavor + "=flavor"},
		Pattern: "example.com/dependency",
	}
	firstHash, err := first.hash()
	require.NoError(t, err)
	secondHash, err := second.hash()
	require.NoError(t, err)
	assert.Equal(t, firstHash, secondHash)
	assert.Equal(t, "/tmp/first.json", first.reverseVariantPath)
	assert.Equal(t, "flavor", first.ReverseVariantFlavor)
	assert.ElementsMatch(t, []string{
		envVarReverseVariant + "=/tmp/first.json",
		envVarReverseVariantFlavor + "=flavor",
	}, resolveEnvironment(context.Background(), &first))

	second.Env = []string{envVarReverseVariant + "=/tmp/second.json", envVarReverseVariantFlavor + "=other"}
	second.canonical = false
	secondHash, err = second.hash()
	require.NoError(t, err)
	assert.NotEqual(t, firstHash, secondHash)
}

func TestFindPackage(t *testing.T) {
	ordinary := &packages.Package{ID: "ordinary", PkgPath: "example.com/subject"}
	variant := &packages.Package{ID: "variant", PkgPath: "example.com/subject", ForTest: "example.com/subject"}
	assert.Same(t, ordinary, findPackage([]*packages.Package{variant, ordinary}, "example.com/subject"))
	assert.Nil(t, findPackage([]*packages.Package{variant}, "example.com/subject"))
}

func TestPackageSourceDirUsesOtherFiles(t *testing.T) {
	pkg := &packages.Package{OtherFiles: []string{filepath.Join("module", "subject", "subject.swig")}}
	assert.Equal(t, filepath.Join("module", "subject"), packageSourceDir(pkg))
}

func TestInternalImportBridge(t *testing.T) {
	rootDir := filepath.Join(t.TempDir(), "dep", "internal", "root")
	root := &packages.Package{
		PkgPath: "example.com/module/dep/internal/root",
		GoFiles: []string{filepath.Join(rootDir, "root.go")},
	}
	key := sha256.Sum256([]byte("bridge"))

	bridge, needed, err := internalImportBridge(root, "example.com/module/subject", key)
	require.NoError(t, err)
	require.True(t, needed)
	assert.Equal(t, "example.com/module/dep/orchestrion_test_variant_17f29b073143d8cd", bridge.importPath)
	assert.Equal(t, filepath.Join(filepath.Dir(filepath.Dir(rootDir)), "orchestrion_test_variant_17f29b073143d8cd", "bridge.go"), bridge.virtualPath)
	assert.Equal(t, "package orchestrion_test_variant_bridge\n\nimport _ \"example.com/module/dep/internal/root\"\n", string(bridge.source))

	_, needed, err = internalImportBridge(root, "example.com/module/dep/subject", key)
	require.NoError(t, err)
	assert.False(t, needed)

	_, needed, err = internalImportBridge(root, "example.com/module/depextra/subject", key)
	require.NoError(t, err)
	assert.True(t, needed)
}

func TestInternalImportBridgeRejectsNestedInternalRoot(t *testing.T) {
	root := &packages.Package{
		PkgPath: "example.com/module/internal/dep/internal/root",
		GoFiles: []string{filepath.Join(t.TempDir(), "internal", "dep", "internal", "root", "root.go")},
	}
	_, _, err := internalImportBridge(root, "example.net/subject", sha256.Sum256([]byte("bridge")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nested internal")
}

func TestCollectCoverageVariantClosure(t *testing.T) {
	const target = "example.com/subject"
	subject := &packages.Package{ID: target, PkgPath: target, ExportFile: "/subject.a"}
	unrelated := &packages.Package{ID: "example.com/unrelated", PkgPath: "example.com/unrelated", ExportFile: "/unrelated.a"}
	middle := &packages.Package{
		ID:         "example.com/middle",
		PkgPath:    "example.com/middle",
		ExportFile: "/middle.a",
		Imports:    map[string]*packages.Package{target: subject},
	}
	root := &packages.Package{
		ID:         "example.com/root",
		PkgPath:    "example.com/root",
		ExportFile: "/root.a",
		Imports: map[string]*packages.Package{
			middle.PkgPath:    middle,
			unrelated.PkgPath: unrelated,
		},
	}
	resp := make(ResolveResponse)
	require.NoError(t, collectCoverageVariantClosure(resp, root, target, make(map[string]bool)))
	assert.Equal(t, ResolvedArchive{ExportFile: "/root.a", ForTest: target}, resp[root.PkgPath])
	assert.Equal(t, ResolvedArchive{ExportFile: "/middle.a", ForTest: target}, resp[middle.PkgPath])
	assert.NotContains(t, resp, target)
	assert.NotContains(t, resp, unrelated.PkgPath)
}

func TestCollectTestVariantClosureRequiresExports(t *testing.T) {
	const forTest = "example.com/subject"
	root := &packages.Package{
		ID:         "example.com/root [example.com/subject.test]",
		PkgPath:    "example.com/root",
		ForTest:    forTest,
		ExportFile: "/root.a",
		Imports: map[string]*packages.Package{
			"example.com/middle": {
				ID:      "example.com/middle [example.com/subject.test]",
				PkgPath: "example.com/middle",
				ForTest: forTest,
			},
		},
	}
	err := collectTestVariantClosure(make(ResolveResponse), root, forTest, make(map[string]bool))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "example.com/middle")
}

func TestCollectSyntheticImporters(t *testing.T) {
	const forTest = "example.com/subject"
	closure := ResolveResponse{
		"example.com/linkdep": {ExportFile: "/linkdep.a", ForTest: forTest},
	}
	pkgs := []*packages.Package{
		// The package under test stays authoritative and is never replaced.
		{ID: forTest + " [" + forTest + ".test]", PkgPath: forTest, ForTest: forTest, ExportFile: "/subject.a"},
		// Ordinary packages are not part of the test-variant universe.
		{ID: "example.com/ordinary", PkgPath: "example.com/ordinary", ExportFile: "/ordinary.a"},
		// Already part of the synthetic dependency's closure.
		{ID: "example.com/linkdep", PkgPath: "example.com/linkdep", ForTest: forTest, ExportFile: "/linkdep.a"},
		// An unrelated test variant is not an importer of the synthetic dependency.
		{ID: "example.com/unrelated [" + forTest + ".test]", PkgPath: "example.com/unrelated", ForTest: forTest, ExportFile: "/unrelated-test.a"},
		// A package that only imports the synthetic dependency transitively (for
		// example through an internal import bridge) did not receive the dependency
		// directly in its importcfg and must not be marked as a rebuilt importer.
		{ID: "example.com/bridged [" + forTest + ".test]", PkgPath: "example.com/bridged", ForTest: forTest, ExportFile: "/bridged.a", Imports: map[string]*packages.Package{
			"example.com/bridge": {
				ID:      "example.com/bridge [" + forTest + ".test]",
				PkgPath: "example.com/bridge",
				ForTest: forTest,
				Imports: map[string]*packages.Package{
					"example.com/linkdep": {ID: "example.com/linkdep [" + forTest + ".test]", PkgPath: "example.com/linkdep", ForTest: forTest},
				},
			},
		}},
		// The external test package imports the synthetic dependency directly and
		// must be replaced together with it.
		{ID: forTest + "_test [" + forTest + ".test]", PkgPath: forTest + "_test", ForTest: forTest, ExportFile: "/external.a", Imports: map[string]*packages.Package{
			"example.com/linkdep": {ID: "example.com/linkdep [" + forTest + ".test]", PkgPath: "example.com/linkdep", ForTest: forTest},
		}},
	}
	require.NoError(t, collectSyntheticImporters(closure, pkgs, "example.com/linkdep", forTest))
	assert.Equal(t, ResolveResponse{
		"example.com/linkdep": {ExportFile: "/linkdep.a", ForTest: forTest},
		forTest + "_test":     {ExportFile: "/external.a", ForTest: forTest, Importer: true},
	}, closure)
}

func TestCollectSyntheticImportersRequiresExports(t *testing.T) {
	const forTest = "example.com/subject"
	pkgs := []*packages.Package{
		{ID: forTest + "_test [" + forTest + ".test]", PkgPath: forTest + "_test", ForTest: forTest, Imports: map[string]*packages.Package{
			"example.com/linkdep": {ID: "example.com/linkdep [" + forTest + ".test]", PkgPath: "example.com/linkdep", ForTest: forTest},
		}},
	}
	err := collectSyntheticImporters(make(ResolveResponse), pkgs, "example.com/linkdep", forTest)
	require.Error(t, err)
	assert.Contains(t, err.Error(), forTest+"_test")
}

func TestTestVariantOverlay(t *testing.T) {
	source, err := testVariantOverlay("subject", "example.com/linkdep")
	require.NoError(t, err)
	assert.Equal(t, "//orchestrion:ignore\npackage subject_test\n\nimport (\n\t_ \"example.com/linkdep\"\n\t\"testing\"\n)\n\nfunc TestOrchestrionLinkDeps(*testing.T) {}\n", string(source))
}

func TestResolveTestTargetProvenanceComparesFingerprints(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, contents string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	writeFile("go.mod", "module example.com/covprov\n\ngo 1.25\n")
	writeFile("subject/subject.go", "package subject\n\nfunc Value() int { return 42 }\n")
	writeFile("subject/subject_test.go", "package subject_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/covprov/subject\"\n)\n\nfunc TestValue(t *testing.T) { if subject.Value() != 42 { t.Fail() } }\n")

	const target = "example.com/covprov/subject"
	baseCfg := packages.Config{
		Context: context.Background(),
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedDeps,
		Dir:     dir,
		Env:     os.Environ(),
	}
	coveredCfg := baseCfg
	coveredCfg.BuildFlags = []string{"-cover", "-coverpkg=" + target}

	loaded, err := packages.Load(&coveredCfg, target)
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.NoError(t, packageErrors(loaded))

	coveredFirst, err := buildAndCaptureLibraryArchives(context.Background(), coveredCfg, target, loaded[0], t.TempDir())
	require.NoError(t, err)
	plainFirst, err := buildAndCaptureLibraryArchives(context.Background(), baseCfg, target, loaded[0], t.TempDir())
	require.NoError(t, err)

	req := &ResolveRequest{
		Dir:            dir,
		Pattern:        target,
		TestVariantFor: target,
		TempDir:        t.TempDir(),
	}

	// Same archive content at different temp paths must not mark ForTest.
	sameResp, err := resolveTestTargetProvenance(
		context.Background(),
		req,
		ResolveResponse{target: {ExportFile: coveredFirst[target]}},
		coveredCfg,
	)
	require.NoError(t, err)
	assert.Empty(t, sameResp[target].ForTest)

	// Different archive content (uncovered vs covered) must mark ForTest.
	diffResp, err := resolveTestTargetProvenance(
		context.Background(),
		req,
		ResolveResponse{target: {ExportFile: plainFirst[target]}},
		coveredCfg,
	)
	require.NoError(t, err)
	assert.Equal(t, target, diffResp[target].ForTest)
}
