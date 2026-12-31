// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package aspect

import (
	"testing"

	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/DataDog/orchestrion/internal/toolexec/aspect/linkdeps"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeResolvedArchives(t *testing.T) {
	const target = "example.com/subject"
	reg := importcfg.ImportConfig{PackageFile: map[string]string{
		target:               "/authoritative-subject.a",
		"example.com/shared": "/outer-shared.a",
	}}
	updates, err := mergeResolvedArchives(&reg, pkgs.ResolveResponse{
		"example.com/shared":  {ExportFile: "/resolver-shared.a"},
		"example.com/missing": {ExportFile: "/missing.a"},
		"example.com/variant": {ExportFile: "/variant.a", ForTest: target},
	}, target)
	require.NoError(t, err)
	assert.Equal(t, "/outer-shared.a", reg.PackageFile["example.com/shared"])
	assert.Equal(t, "/missing.a", reg.PackageFile["example.com/missing"])
	assert.Equal(t, "/variant.a", reg.PackageFile["example.com/variant"])
	assert.Equal(t, "/authoritative-subject.a", reg.PackageFile[target])
	assert.Equal(t, map[string]string{
		"example.com/missing": "/missing.a",
		"example.com/variant": "/variant.a",
	}, updates)
}

func TestRejectSyntheticVariantDependency(t *testing.T) {
	const target = "example.com/subject"
	variant := pkgs.ResolvedArchive{ExportFile: "/middle.a", ForTest: target}
	ordinary := pkgs.ResolvedArchive{ExportFile: "/ordinary.a"}
	require.Error(t, rejectSyntheticVariantDependency("example.com/root", "example.com/middle", target, true, variant))
	require.NoError(t, rejectSyntheticVariantDependency("example.com/root", "example.com/middle", target, false, variant))
	require.NoError(t, rejectSyntheticVariantDependency("", "example.com/middle", target, true, variant))
	require.NoError(t, rejectSyntheticVariantDependency("example.com/root", "example.com/ordinary", target, true, ordinary))

	mixed := pkgs.ResolveResponse{
		"example.com/ordinary": ordinary,
		"example.com/variant":  variant,
	}
	require.NoError(t, rejectResolvedSyntheticVariantDependency("example.com/root", "example.com/ordinary", target, true, mixed))
	require.Error(t, rejectResolvedSyntheticVariantDependency("example.com/root", "example.com/variant", target, true, mixed))
}

func TestRejectSatisfiedSyntheticDependency(t *testing.T) {
	const target = "example.com/subject"
	variant := pkgs.ResolvedArchive{ForTest: target}
	ordinary := pkgs.ResolvedArchive{}
	require.Error(t, rejectSatisfiedSyntheticDependency("example.com/root", target, target, linkdeps.ImportDependency, variant))
	require.NoError(t, rejectSatisfiedSyntheticDependency("example.com/root", target, target, linkdeps.ImportDependency, ordinary))
	require.NoError(t, rejectSatisfiedSyntheticDependency("example.com/root", target, target, linkdeps.RelocationDependency, variant))
	require.NoError(t, rejectSatisfiedSyntheticDependency(target, target, target, linkdeps.RelocationDependency, variant))
}

func TestSelectImporters(t *testing.T) {
	const target = "example.com/subject"
	const externalTest = target + "_test"
	importer := pkgs.ResolveResponse{
		externalTest: {ExportFile: "/external.a", ForTest: target, Importer: true},
	}

	roots := make(map[string]string)
	require.NoError(t, selectImporters(importer, "example.com/one", target, roots))
	assert.Equal(t, map[string]string{externalTest: "example.com/one"}, roots)

	// The same dependency resolving again is not a conflict.
	require.NoError(t, selectImporters(importer, "example.com/one", target, roots))

	// A second dependency would select its own overlay of the same importer.
	err := selectImporters(importer, "example.com/two", target, roots)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "example.com/one")
	assert.Contains(t, err.Error(), "example.com/two")

	// Archives that are not importers do not conflict.
	require.NoError(t, selectImporters(pkgs.ResolveResponse{
		"example.com/other": {ExportFile: "/other.a", ForTest: target},
	}, "example.com/three", target, roots))
}

func TestImporterRebuilt(t *testing.T) {
	const target = "example.com/subject"
	const externalTest = target + "_test"
	variant := pkgs.ResolvedArchive{ExportFile: "/variant.a", ForTest: target}

	// A resolution that rebuilt the importer itself against the test variant.
	assert.True(t, importerRebuilt(externalTest, "/outer.a", target, nil, pkgs.ResolveResponse{
		externalTest: variant,
	}))
	// An archive that was already replaced by a rebuilt one.
	assert.True(t, importerRebuilt(externalTest, "/rebuilt.a", target, map[string]string{
		externalTest: "/rebuilt.a",
	}, nil))
	// The generated test main is compiled with the resolved import configuration.
	assert.True(t, importerRebuilt(target+".test", "/testmain.a", target, nil, nil))
	// Nothing was rebuilt for the importer.
	assert.False(t, importerRebuilt(externalTest, "/outer.a", target, nil, pkgs.ResolveResponse{
		"example.com/other": variant,
	}))
	assert.False(t, importerRebuilt(externalTest, "/outer.a", target, nil, nil))
	// Without a package under test there are no test variants.
	assert.False(t, importerRebuilt(externalTest, "/outer.a", "", nil, pkgs.ResolveResponse{
		externalTest: variant,
	}))
}

func TestMergeResolvedArchivesRejectsWrongVariantTarget(t *testing.T) {
	reg := importcfg.ImportConfig{PackageFile: make(map[string]string)}
	_, err := mergeResolvedArchives(&reg, pkgs.ResolveResponse{
		"example.com/variant": {ExportFile: "/variant.a", ForTest: "example.com/other"},
	}, "example.com/subject")
	require.Error(t, err)
}
