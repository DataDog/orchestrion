// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/orchestrion/internal/goflags"
	"github.com/rs/zerolog"
	"golang.org/x/tools/go/packages"
)

type (
	// ExportDataRequest asks the job server for type export files and package
	// names produced by `go list -export` (Go 1.28's decoupled type export
	// pipeline) without running `cmd/compile` or `-toolexec`.
	ExportDataRequest struct {
		Dir      string   `json:"dir"`
		Env      []string `json:"env,omitempty"`
		Patterns []string `json:"patterns"`
		ForTest  string   `json:"forTest,omitempty"`
	}

	// PackageExportData holds the declared package name and type export file path
	// for a single package.
	PackageExportData struct {
		Name       string `json:"name"`
		ExportFile string `json:"exportFile"`
	}

	// ExportDataResponse maps canonical package import paths to their export data.
	ExportDataResponse map[string]PackageExportData
)

func NewExportDataRequest(dir string, patterns []string, forTest string) ExportDataRequest {
	return ExportDataRequest{
		Dir:      dir,
		Env:      os.Environ(),
		Patterns: patterns,
		ForTest:  forTest,
	}
}

func (ExportDataRequest) Subject() string               { return exportDataSubject }
func (ExportDataRequest) ResponseIs(ExportDataResponse) {}
func (r ExportDataRequest) ForeachSpanTag(set func(key string, value any)) {
	set("request.dir", r.Dir)
	set("request.patterns.count", len(r.Patterns))
	if r.ForTest != "" {
		set("request.for-test", r.ForTest)
	}
}

func canonicalizeExportEnv(env []string) []string {
	if len(env) == 0 {
		env = os.Environ()
	}
	named := make(map[string]string, len(env))
	names := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if _, ignore := envIgnoreList[name]; ignore {
			continue
		}
		if _, found := named[name]; !found {
			names = append(names, name)
		}
		named[name] = kv
	}
	slices.Sort(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, named[name])
	}
	return out
}

func exportNamespaceKey(dir string, forTest string, canonicalEnv []string) (string, error) {
	hash := sha512.New()
	if err := json.NewEncoder(hash).Encode(struct {
		Dir     string
		ForTest string
		Env     []string
	}{
		Dir:     dir,
		ForTest: forTest,
		Env:     canonicalEnv,
	}); err != nil {
		return "", err
	}
	var sum [sha512.Size]byte
	return base64.URLEncoding.EncodeToString(hash.Sum(sum[:0])), nil
}

func (s *service) exportData(ctx context.Context, req ExportDataRequest) (ExportDataResponse, error) {
	canonicalEnv := canonicalizeExportEnv(req.Env)
	ordinaryNSKey, err := exportNamespaceKey(req.Dir, "", canonicalEnv)
	if err != nil {
		return nil, err
	}

	resp := make(ExportDataResponse, len(req.Patterns))
	if req.ForTest != "" {
		testNSKey, err := exportNamespaceKey(req.Dir, req.ForTest, canonicalEnv)
		if err != nil {
			return nil, err
		}
		testLoaded, err := s.exportLoads.Load(testNSKey, func() (ExportDataResponse, error) {
			return loadExportData(ctx, exportLoad{
				dir:      req.Dir,
				env:      canonicalEnv,
				forTest:  req.ForTest,
				patterns: []string{req.ForTest},
			})
		})
		if err != nil {
			return nil, err
		}
		maps.Copy(resp, testLoaded)
	}

	var missing []string
	s.exportMu.RLock()
	for _, p := range req.Patterns {
		if p == "" || p == "unsafe" {
			continue
		}
		if _, ok := resp[p]; ok {
			continue
		}
		if entry, ok := s.exportEntries[ordinaryNSKey+"\x00"+p]; ok {
			resp[p] = entry
		} else {
			missing = append(missing, p)
		}
	}
	s.exportMu.RUnlock()

	if len(missing) == 0 {
		return resp, nil
	}

	slices.Sort(missing)
	missing = slices.Compact(missing)

	loadKey := ordinaryNSKey + "\x00" + strings.Join(missing, "\x00")
	loaded, err := s.exportLoads.Load(loadKey, func() (ExportDataResponse, error) {
		return loadExportData(ctx, exportLoad{
			dir:      req.Dir,
			env:      canonicalEnv,
			patterns: missing,
		})
	})
	if err != nil {
		return nil, err
	}

	s.exportMu.Lock()
	for pkgPath, entry := range loaded {
		s.exportEntries[ordinaryNSKey+"\x00"+pkgPath] = entry
	}
	s.exportMu.Unlock()

	for pkgPath, entry := range loaded {
		if _, exists := resp[pkgPath]; !exists {
			resp[pkgPath] = entry
		}
	}
	return resp, nil
}

// commandLineArguments is the import path Go gives to the synthetic package it
// builds from a list of .go files given on the command line. `go list` cannot
// load this package by name. It needs the original file list.
const commandLineArguments = "command-line-arguments"

func isCommandLineArguments(pkgPath string) bool {
	return pkgPath == commandLineArguments || pkgPath == commandLineArguments+"_test"
}

// exportLoadPatterns returns the patterns to pass to `go list -export`. If
// forTest is the synthetic command-line-arguments package, it returns goFiles,
// because `go list` can only rebuild that package from its file list.
func exportLoadPatterns(forTest string, patterns []string, goFiles []string) ([]string, error) {
	if forTest == commandLineArguments {
		if len(goFiles) == 0 {
			return nil, fmt.Errorf("no .go files found on the go command line to load %q", commandLineArguments)
		}
		return goFiles, nil
	}

	loadPatterns := make([]string, 0, len(patterns)+1)
	for _, p := range patterns {
		if isCommandLineArguments(p) {
			// The synthetic package cannot be loaded by name. Only a test load with
			// the original file list can provide it.
			continue
		}
		loadPatterns = append(loadPatterns, p)
	}
	if forTest != "" && !slices.Contains(loadPatterns, forTest) {
		loadPatterns = append(loadPatterns, forTest)
	}
	return loadPatterns, nil
}

// exportLoad describes one `go list -export` run.
type exportLoad struct {
	dir      string
	env      []string
	forTest  string
	patterns []string
}

func loadExportData(ctx context.Context, load exportLoad) (ExportDataResponse, error) {
	log := zerolog.Ctx(ctx)
	goFlags, flagsErr := goflags.Flags(ctx)
	if flagsErr != nil {
		log.Warn().Err(flagsErr).Msg("Failed to obtain go build flags for export data")
	}
	return loadExportDataWithFlags(ctx, load, goFlags)
}

func loadExportDataWithFlags(
	ctx context.Context,
	load exportLoad,
	goFlags goflags.CommandFlags,
) (_ ExportDataResponse, err error) {
	span, ctx := tracer.StartSpanFromContext(ctx, "pkgs.ExportData")
	defer func() { span.Finish(tracer.WithError(err)) }()

	forTest := load.forTest
	loadPatterns, err := exportLoadPatterns(forTest, load.patterns, goFlags.GoFiles)
	if err != nil {
		return nil, err
	}
	if len(loadPatterns) == 0 {
		return make(ExportDataResponse), nil
	}

	goFlags = goFlags.Except("-a", "-toolexec")
	buildFlags := append(goFlags.Slice(), "-toolexec=")

	cfg := &packages.Config{
		Context: ctx,
		Mode: packages.NeedName | packages.NeedExportFile |
			packages.NeedImports | packages.NeedDeps | packages.NeedForTest,
		Dir:        load.dir,
		Env:        load.env,
		BuildFlags: buildFlags,
		Tests:      forTest != "",
	}

	loaded, err := packages.Load(cfg, loadPatterns...)
	if err != nil {
		return nil, fmt.Errorf("loading export data: %w", err)
	}

	result := make(ExportDataResponse)
	preferred := make(map[string]bool)
	for _, pkg := range collectPackages(loaded) {
		if pkg.PkgPath == "" || pkg.PkgPath == "unsafe" || pkg.ExportFile == "" {
			continue
		}
		if pkg.ForTest != "" && pkg.ForTest != forTest {
			continue
		}
		isForTest := forTest != "" && pkg.ForTest == forTest
		if _, exists := result[pkg.PkgPath]; exists && (!isForTest || preferred[pkg.PkgPath]) {
			continue
		}
		result[pkg.PkgPath] = PackageExportData{
			Name:       pkg.Name,
			ExportFile: pkg.ExportFile,
		}
		if isForTest {
			preferred[pkg.PkgPath] = true
		}
	}

	return result, nil
}
