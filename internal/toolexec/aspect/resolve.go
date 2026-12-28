// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package aspect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/DataDog/orchestrion/internal/toolexec/aspect/linkdeps"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
)

// resolvePackageFiles attempts to retrieve the archive for the designated import path. It attempts
// to locate the archive for `importPath` and its dependencies using `go list`. If that fails, it
// will try to resolve it using `go get`.
func resolvePackageFiles(ctx context.Context, importPath string, workDir string) (_ pkgs.ResolveResponse, err error) {
	return resolvePackageFilesForTest(ctx, importPath, "", workDir)
}

func resolvePackageFilesForTest(ctx context.Context, importPath string, testVariantFor string, workDir string) (_ pkgs.ResolveResponse, err error) {
	return resolvePackageFilesRequest(ctx, importPath, packageResolveOptions{testVariantFor: testVariantFor, workDir: workDir})
}

// resolvePackageFilesForTestImporters resolves a synthetic dependency for the tests of
// the package under test and also returns the packages that import the dependency. The
// caller needs them to replace the importer archives that reference the test variants.
func resolvePackageFilesForTestImporters(ctx context.Context, importPath string, testVariantFor string, workDir string) (_ pkgs.ResolveResponse, err error) {
	return resolvePackageFilesRequest(ctx, importPath, packageResolveOptions{
		testVariantFor:            testVariantFor,
		includeSyntheticImporters: true,
		workDir:                   workDir,
	})
}

func resolveReversePackageFilesForTest(ctx context.Context, importPath string, testVariantFor string, authoritativeTarget string, workDir string) (_ pkgs.ResolveResponse, err error) {
	return resolvePackageFilesRequest(ctx, importPath, packageResolveOptions{
		testVariantFor:      testVariantFor,
		authoritativeTarget: authoritativeTarget,
		reverse:             true,
		workDir:             workDir,
	})
}

type packageResolveOptions struct {
	testVariantFor            string
	authoritativeTarget       string
	reverse                   bool
	includeSyntheticImporters bool
	workDir                   string
}

func resolvePackageFilesRequest(ctx context.Context, importPath string, options packageResolveOptions) (_ pkgs.ResolveResponse, err error) {
	span, ctx := tracer.StartSpanFromContext(ctx, "aspect.resolvePackageFiles",
		tracer.ResourceName(importPath),
	)
	defer func() { span.Finish(tracer.WithError(err)) }()

	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	conn, err := client.FromEnvironment(ctx, options.workDir)
	if err != nil {
		return nil, err
	}

	req := pkgs.NewResolveRequest(cwd, importPath)
	req.TestVariantFor = options.testVariantFor
	req.ReverseTestVariant = options.reverse
	req.AuthoritativeTarget = options.authoritativeTarget
	req.IncludeSyntheticImporters = options.includeSyntheticImporters
	if options.workDir != "" {
		// Nest the future GOTMPDIR under this $WORK directory, so that builds with `-work` are nested,
		// and the root work tree contains all child work trees involved in resolutions.
		req.TempDir = filepath.Join(options.workDir, "__tmp__")
	}
	archives, err := client.Request(
		ctx,
		conn,
		req,
	)
	if err != nil {
		return nil, err
	}

	// Check for missing archives...
	var found bool
	for ip, arch := range archives {
		if arch.ExportFile == "" {
			return nil, fmt.Errorf("no archive found for %q", ip)
		}
		if ip == importPath {
			found = true
		}
	}

	if !found {
		return nil, fmt.Errorf("resolution did not include requested package %q", importPath)
	}

	return archives, nil
}

func newTestTargetProvenanceResolver(ctx context.Context, testVariantFor string, workDir string) func() (pkgs.ResolvedArchive, error) {
	var cached *pkgs.ResolvedArchive
	return func() (pkgs.ResolvedArchive, error) {
		if cached != nil {
			return *cached, nil
		}
		archives, err := resolvePackageFilesForTest(ctx, testVariantFor, testVariantFor, workDir)
		if err != nil {
			return pkgs.ResolvedArchive{}, err
		}
		selected := archives[testVariantFor]
		cached = &selected
		return selected, nil
	}
}

// importerRebuilt reports whether the importing archive was built against the
// archives selected for the tests of the package under test. Such an importer may
// use test-variant archives for its synthetic dependencies.
func importerRebuilt(importPath string, archive string, testVariantFor string, variantArchives map[string]string, deps pkgs.ResolveResponse) bool {
	if testVariantFor == "" {
		return false
	}
	if variantArchives[importPath] == archive {
		return true
	}
	if importPath == testVariantFor+".test" {
		// The generated test main is compiled with the import configuration that
		// this package resolved for the test binary.
		return true
	}
	selected, found := deps[importPath]
	return found && selected.ForTest == testVariantFor
}

func rejectSatisfiedSyntheticDependency(parent string, dependency string, testVariantFor string, kind linkdeps.DependencyKind, selected pkgs.ResolvedArchive) error {
	if dependency != testVariantFor || testVariantFor == "" {
		return nil
	}
	return rejectSyntheticVariantDependency(parent, dependency, testVariantFor, kind == linkdeps.ImportDependency, selected)
}

func rejectResolvedSyntheticVariantDependency(parent string, dependency string, testVariantFor string, requiresRebuild bool, archives pkgs.ResolveResponse) error {
	return rejectSyntheticVariantDependency(parent, dependency, testVariantFor, requiresRebuild, archives[dependency])
}

func rejectSyntheticVariantDependency(parent string, dependency string, testVariantFor string, requiresRebuild bool, selected pkgs.ResolvedArchive) error {
	if parent == "" || !requiresRebuild || testVariantFor == "" || selected.ForTest != testVariantFor {
		return nil
	}
	return fmt.Errorf("synthetic dependency %q discovered through archive %q requires a test variant for %q; an archive in that synthetic dependency closure was compiled without this edge in Go's package graph and cannot safely use the variant. This can be fixed by moving the tests into a separate '*_test' package", dependency, parent, testVariantFor)
}

func mergeResolvedArchives(reg *importcfg.ImportConfig, archives pkgs.ResolveResponse, testVariantFor string) (map[string]string, error) {
	changed := make(map[string]string)
	for importPath, archive := range archives {
		if archive.ForTest != "" && archive.ForTest != testVariantFor {
			return nil, fmt.Errorf("resolved archive %q targets tests for %q, want %q", importPath, archive.ForTest, testVariantFor)
		}
		if importPath == testVariantFor {
			return nil, fmt.Errorf("resolver attempted to replace authoritative package-under-test archive %q", importPath)
		}
		current, found := reg.PackageFile[importPath]
		if found && (archive.ForTest == "" || current == archive.ExportFile) {
			continue
		}
		reg.PackageFile[importPath] = archive.ExportFile
		changed[importPath] = archive.ExportFile
	}
	return changed, nil
}
