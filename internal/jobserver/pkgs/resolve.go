// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/orchestrion/internal/binpath"
	"github.com/DataDog/orchestrion/internal/goflags"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/rs/zerolog"
	"golang.org/x/tools/go/packages"
)

type (
	// ResolvedArchive identifies an export archive and, when non-empty, the test target for which
	// Go rebuilt it.
	ResolvedArchive struct {
		ExportFile string `json:"exportFile"`
		ForTest    string `json:"forTest,omitempty"`
		// Importer marks an archive that the nested build compiled for a package
		// that imports the synthetic dependency, such as the external test package
		// of the package under test. Its archive references the test-variant archives
		// and must be replaced together with them.
		Importer bool `json:"importer,omitempty"`
	}
	// ResolveResponse maps package import paths to their resolved export archives.
	ResolveResponse map[string]ResolvedArchive
)

func (s *service) resolve(ctx context.Context, req *ResolveRequest) (ResolveResponse, error) {
	log := zerolog.Ctx(ctx)

	// Make sure all children jobs connect to THIS jobserver; this is more efficient than checking for
	// the local file system beacon.
	req.Env = append(req.Env, fmt.Sprintf("%s=%s", client.EnvVarJobserverURL, s.serverURL))
	req.canonicalize()

	reqHash, err := req.hash()
	if err != nil {
		return nil, err
	}

	if req.resolveParentID != "" {
		if err := s.graph.AddEdge(req.resolveParentID, req.toolexecImportpath); err != nil {
			return nil, err
		}
		defer s.graph.RemoveEdge(req.resolveParentID, req.toolexecImportpath)
	}

	resolved, err := s.resolved.Load(reqHash, func() (_ resolvedPackageSet, err error) {
		if req.TestVariantFor == "" {
			return loadResolvedPackages(ctx, req, *log)
		}
		if req.ReverseTestVariant {
			return s.resolveReverseTestVariant(ctx, req, *log)
		}

		ordinaryReq := *req
		ordinaryReq.TestVariantFor = ""
		ordinaryReq.IncludeSyntheticImporters = false
		ordinaryHash, err := ordinaryReq.hash()
		if err != nil {
			return resolvedPackageSet{}, err
		}
		ordinary, err := s.resolved.Load(ordinaryHash, func() (resolvedPackageSet, error) {
			return loadResolvedPackages(ctx, &ordinaryReq, *log)
		})
		if err != nil {
			return resolvedPackageSet{}, err
		}
		if ordinary.buildFlagsErr != "" {
			return resolvedPackageSet{}, fmt.Errorf("obtaining Go build flags for test variant resolution: %s", ordinary.buildFlagsErr)
		}

		resp := maps.Clone(ordinary.response)
		config := ordinary.config
		config.Env = resolveEnvironment(ctx, req)
		config.BuildFlags = slices.Clone(config.BuildFlags)
		if ordinary.testCoverpkgInferred {
			coveragePackages := slices.Clone(ordinary.testPackagesWithoutTests)
			if !slices.Contains(coveragePackages, req.TestVariantFor) {
				coveragePackages = append(coveragePackages, req.TestVariantFor)
			}
			config.BuildFlags = scopeInferredTestCoverage(config.BuildFlags, ordinary.testCoverageMode, coveragePackages)
		}
		resp, err = mergeTestVariant(ctx, req, ordinary.packages, resp, config)
		if err != nil {
			return resolvedPackageSet{}, err
		}
		return resolvedPackageSet{response: resp}, nil
	})
	if err != nil {
		return nil, err
	}
	return resolved.response, nil
}

func loadResolvedPackages(ctx context.Context, req *ResolveRequest, log zerolog.Logger) (_ resolvedPackageSet, err error) {
	log = log.With().Str("pattern", req.Pattern).Logger()
	ctx = log.WithContext(ctx)

	span, ctx := tracer.StartSpanFromContext(ctx, "pkgs.Resolve")
	defer func() { span.Finish(tracer.WithError(err)) }()

	log.Trace().Str("dir", req.Dir).Msg("pkgs.Resolve starting")

	if req.TempDir != "" {
		if err := os.MkdirAll(req.TempDir, 0o755); err != nil {
			return resolvedPackageSet{}, fmt.Errorf("creating temporary directory %q: %w", req.TempDir, err)
		}
	}
	env := resolveEnvironment(ctx, req)

	goFlags, flagsErr := goflags.Flags(ctx)
	var flagsErrText string
	if flagsErr != nil {
		flagsErrText = flagsErr.Error()
		log.Warn().Err(flagsErr).Msg("Failed to obtain go build flags")
	}
	goFlags = goFlags.Except(
		"-a",
		"-toolexec",
	)
	testCoverpkgInferred := goFlags.TestCoverpkgInferred
	testCoverageMode, _ := goFlags.Get("-covermode")
	testPackagesWithoutTests := slices.Clone(goFlags.TestPackagesWithoutTests)
	buildFlags := append(goFlags.Slice(), fmt.Sprintf("-toolexec=%q toolexec", binpath.Orchestrion))
	if testCoverpkgInferred {
		// With implicit test coverage, packages that have tests are covered only in
		// their own test binaries. Command-line packages without tests are instead
		// covered in their ordinary form and shared by all of those binaries.
		buildFlags = scopeInferredTestCoverage(buildFlags, testCoverageMode, testPackagesWithoutTests)
	}
	loadConfig := &packages.Config{
		Context:    ctx,
		Mode:       packages.NeedFiles | packages.NeedDeps | packages.NeedImports | packages.NeedName | packages.NeedModule,
		Dir:        req.Dir,
		Env:        env,
		BuildFlags: buildFlags,
		Logf: func(format string, args ...any) {
			log.Trace().Str("operation", "packages.Load").Msgf(format, args...)
		},
	}
	pkgs, err := packages.Load(loadConfig, req.Pattern)
	if err != nil {
		log.Error().Str("pattern", req.Pattern).Err(err).Msg("pkgs.Resolve failed")
		return resolvedPackageSet{}, err
	}
	if len(pkgs) == 0 {
		return resolvedPackageSet{}, fmt.Errorf("no packages returned for pattern: %q", req.Pattern)
	}
	if err := packageErrors(pkgs); err != nil {
		log.Error().Str("pattern", req.Pattern).Err(err).Msg("pkgs.Resolve failed")
		return resolvedPackageSet{}, err
	}

	captured := make(map[string]string)
	for _, root := range pkgs {
		if root.PkgPath != "" && captured[root.PkgPath] != "" {
			continue
		}
		pattern := req.Pattern
		if len(pkgs) > 1 && root.PkgPath != "" {
			pattern = root.PkgPath
		}
		rootCaptured, err := buildAndCaptureOrdinaryArchives(ctx, *loadConfig, pattern, root, req.TempDir)
		if err != nil {
			log.Error().Str("pattern", pattern).Err(err).Msg("pkgs.Resolve archive build failed")
			return resolvedPackageSet{}, err
		}
		for k, v := range rootCaptured {
			if v != "" {
				captured[k] = v
			}
		}
	}
	assignCapturedExportFiles(pkgs, captured)

	resp := make(ResolveResponse)
	var errs error
	for _, pkg := range pkgs {
		errs = errors.Join(errs, resp.mergeFrom(pkg))
	}
	if errs != nil {
		log.Error().Str("pattern", req.Pattern).Err(errs).Msg("pkgs.Resolve failed")
		return resolvedPackageSet{}, errs
	}

	log.Trace().Any("result", resp).Msg("pkgs.Resolve finished")
	return resolvedPackageSet{
		response:                 resp,
		packages:                 pkgs,
		config:                   *loadConfig,
		buildFlagsErr:            flagsErrText,
		testCoverpkgInferred:     testCoverpkgInferred,
		testCoverageMode:         testCoverageMode,
		testPackagesWithoutTests: testPackagesWithoutTests,
	}, nil
}

func scopeInferredTestCoverage(buildFlags []string, mode string, pkgs []string) []string {
	result := stripCaptureCoverageFlags(buildFlags)
	if len(pkgs) == 0 {
		return result
	}
	result = append(result, "-cover", "-coverpkg="+strings.Join(pkgs, ","))
	if mode != "" {
		result = append(result, "-covermode="+mode)
	}
	return result
}

func buildFlagsHaveCoverage(buildFlags []string) bool {
	enabled := false
	for i := 0; i < len(buildFlags); i++ {
		name, value, assigned := splitCaptureFlag(buildFlags[i])
		switch name {
		case "-covermode", "-coverpkg":
			enabled = true
			if !assigned && i+1 < len(buildFlags) {
				i++
			}
		case "-cover":
			if !assigned {
				enabled = true
			} else if parsed, err := strconv.ParseBool(value); err == nil {
				enabled = parsed
			}
		}
	}
	return enabled
}

func (r ResolveResponse) mergeFrom(pkg *packages.Package) error {
	if pkg.PkgPath == "" || pkg.PkgPath == "unsafe" || r[pkg.PkgPath].ExportFile != "" {
		// Ignore the "unsafe" package (no archive file, ever), packages with an empty import path
		// (standard library), and those already present in the map (already processed previously).
		return nil
	}

	var errs error
	for _, err := range pkg.Errors {
		errs = errors.Join(errs, err)
	}

	r[pkg.PkgPath] = ResolvedArchive{ExportFile: pkg.ExportFile}

	for _, dep := range pkg.Imports {
		errs = errors.Join(errs, r.mergeFrom(dep))
	}

	return errs
}
