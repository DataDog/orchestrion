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
	"slices"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/orchestrion/internal/goenv"
	"github.com/DataDog/orchestrion/internal/injector"
	"github.com/DataDog/orchestrion/internal/injector/aspect"
	"github.com/DataDog/orchestrion/internal/injector/config"
	"github.com/DataDog/orchestrion/internal/injector/typed"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/DataDog/orchestrion/internal/toolexec/aspect/linkdeps"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
	"github.com/DataDog/orchestrion/internal/toolexec/proxy"
	"github.com/rs/zerolog"
	"golang.org/x/tools/go/packages"
)

// OrchestrionDirPathElement is the prefix for orchestrion source files in the build output directory.
var OrchestrionDirPathElement = filepath.Join("orchestrion", "src")

func (w Weaver) OnCompile(ctx context.Context, cmd *proxy.CompileCommand) (resErr error) {
	if pkgs.IsCaptureMainPackage(w.ImportPath) {
		return nil
	}
	if pkgs.ResolvingTestVariants() && cmd.Flags.Package == "main" && w.isTestMain() {
		// The nested test main only exists to make cmd/go build affected variants.
		// Its source may come from the build cache without the _testmain.go filename,
		// so identify it from cmd/go's package metadata instead of its input path.
		return nil
	}

	spanOptions := []tracer.StartSpanOption{tracer.ResourceName(w.ImportPath)}
	if w.Variant != "" {
		spanOptions = append(spanOptions, tracer.Tag("variant", w.Variant))
	}
	span, ctx := tracer.StartSpanFromContext(ctx, "Weaver.OnCompile", spanOptions...)
	defer func() { span.Finish(tracer.WithError(resErr)) }()

	logContext := zerolog.Ctx(ctx).With().
		Str("phase", "compile").
		Str("import-path", w.ImportPath)
	if w.Variant != "" {
		logContext = logContext.Str("variant", w.Variant)
	}
	log := logContext.Logger()
	ctx = log.WithContext(ctx)

	imports, err := importcfg.ParseFile(ctx, cmd.Flags.ImportCfg)
	if err != nil {
		return fmt.Errorf("parsing %q: %w", cmd.Flags.ImportCfg, err)
	}

	goMod, err := goenv.GOMOD(".")
	if err != nil {
		if !isStdlibCompilation(cmd) {
			return fmt.Errorf("go env GOMOD: %w", err)
		}
		// Compilations of the standard library can be started with a working directory that is not
		// part of any module; e.g. when a nested `go list -export` (such as the one run by
		// go/importer's default importer to locate standard library export data) drives toolchain
		// executions from $GOROOT. Standard library packages carry no weaving configuration of their
		// own (aspects targeting them come from the user's module, which cannot be identified here),
		// so weave nothing and let the compilation proceed unmodified rather than failing the build.
		log.Debug().Str("import-path", w.ImportPath).Msg("Compiling standard library package outside of any module context; weaving nothing")
		return nil
	}
	goModDir := filepath.Dir(goMod)

	js, err := client.FromEnvironment(ctx, cmd.WorkDir)
	if err != nil {
		return err
	}
	pkgLoader := packageLoader(js)

	cfg, resErr := config.NewLoader(pkgLoader, goModDir, false).Load(ctx)
	if resErr != nil {
		return fmt.Errorf("loading injector configuration: %w", resErr)
	}

	aspects := cfg.Aspects()
	specialBehavior, isSpecial := FindBehaviorOverride(w.ImportPath)
	if isSpecial {
		switch specialBehavior {
		case NeverWeave:
			log.Debug().Str("import-path", w.ImportPath).Msg("Not weaving aspects to prevent circular instrumentation")
			return nil

		case WeaveTracerInternal:
			log.Debug().Str("import-path", w.ImportPath).Msg("Enabling tracer-internal mode")
			aspects = slices.DeleteFunc(aspects, func(a *aspect.Aspect) bool {
				return !a.TracerInternal
			})

		case NoOverride:
			// No-op

		default:
			// Unreachable
			panic(fmt.Sprintf("un-handled behavior override: %d", specialBehavior))
		}
	}

	toolchainVersion, err := cmd.ToolchainVersion(ctx)
	if err != nil {
		return err
	}

	// Both signals are required: cmd.TestMain checks the generated source,
	// while w.isTestMain checks a variant-free ".test" identity because
	// package names can end in ".test".
	isTestMain := cmd.TestMain() && w.isTestMain()

	lookup := imports.Lookup
	var resolvePackageName func(string) (string, error)
	if usesGo128ExportFormat(toolchainVersion) {
		exportLookup := w.newExportDataLookup(ctx, js, goModDir, isTestMain, imports)
		lookup = exportLookup.Lookup
		resolvePackageName = exportLookup.PackageName
	}

	injector := injector.Injector{
		RootConfig:         map[string]string{"httpmode": "wrap"},
		Lookup:             lookup,
		ResolvePackageName: resolvePackageName,
		ImportPath:         w.ImportPath,
		TestMain:           isTestMain,
		ImportMap:          imports.PackageFile,
		GoVersion:          cmd.Flags.Lang,
		ToolchainVersion:   toolchainVersion,
		ModifiedFile: func(file string) string {
			return filepath.Join(cmd.ObjDir(), OrchestrionDirPathElement, cmd.Flags.Package, filepath.Base(file))
		},
	}

	goFiles := cmd.GoFiles()
	results, goLang, resErr := injector.InjectFiles(ctx, goFiles, aspects)
	if resErr != nil {
		return resErr
	}

	if err := cmd.SetLang(goLang); err != nil {
		return err
	}

	references := typed.ReferenceMap{}
	for gofile, modFile := range results {
		log.Debug().Str("original", gofile).Str("updated", modFile.Filename).Msg("Replacing argument for modified source code")
		if err := cmd.ReplaceParam(gofile, modFile.Filename); err != nil {
			return fmt.Errorf("replacing %q with %q: %w", gofile, modFile.Filename, err)
		}

		references.Merge(modFile.References)
	}

	if references.Count() == 0 {
		return nil
	}

	_, reversePackageFiles, reverseVariant, err := pkgs.ReverseVariantEnvironment()
	if err != nil {
		return err
	}

	testMainTarget := ""
	if isTestMain {
		testMainTarget = w.packageUnderTest()
	}

	var regUpdated bool
	for depImportPath, kind := range references.Map() {
		if depImportPath == "unsafe" {
			// Unsafe isn't like other go packages, and it does not have an associated archive file.
			continue
		}

		if _, satisfied := imports.PackageFile[depImportPath]; satisfied {
			// Already part of natural dependencies, nothing to do...
			continue
		}

		log.Debug().Stringer("kind", kind).Str("import-path", depImportPath).Msg("Recording synthetic " + linkdeps.Filename + " dependency")
		edgeKind := linkdeps.RelocationDependency
		if kind == typed.ImportStatement {
			edgeKind = linkdeps.ImportDependency
		}
		cmd.LinkDeps.Add(depImportPath, edgeKind)

		if kind != typed.ImportStatement && cmd.Flags.Package != "main" {
			// We cannot attempt to resolve link-time dependencies (relocation targets), as these are
			// typically used to avoid creating dependency cycles. Corollary to this, the `link.deps`
			// file will not contain transitive closures for these packages, so we need to resolve these
			// at link-time. If the package being built is "main", then we can ignore this, as we are at
			// the top-level of a dependency tree anyway, and if we cannot resolve a dependency, then we
			// will not be able to link the final binary.
			continue
		}

		// Imported packages need to be provided in the compilation's importcfg file.
		// Reverse test-variant builds receive the authoritative package-under-test
		// closure from their outer test-main compilation. Using it directly avoids
		// recursively resolving the same synthetic edge and ensures this archive is
		// compiled against the exact fingerprint the outer test binary will link.
		var deps pkgs.ResolveResponse
		if _, found := reversePackageFiles[depImportPath]; reverseVariant && found {
			deps = make(pkgs.ResolveResponse, len(reversePackageFiles))
			for path, archive := range reversePackageFiles {
				deps[path] = pkgs.ResolvedArchive{ExportFile: archive}
			}
		} else if testMainTarget != "" && kind == typed.ImportStatement {
			// A direct import injected into the generated test main must be resolved
			// against the package-under-test test variant before the main is compiled.
			// Otherwise the main compiles against an ordinary archive while linking
			// later selects a test-variant archive with a different fingerprint.
			deps, err = resolvePackageFilesForTest(ctx, depImportPath, testMainTarget, cmd.WorkDir)
			if err != nil {
				return fmt.Errorf("resolving test-main dependency on %s: %w", depImportPath, err)
			}
		} else {
			deps, err = resolvePackageFiles(ctx, depImportPath, cmd.WorkDir)
			if err != nil {
				return fmt.Errorf("resolving woven dependency on %s: %w", depImportPath, err)
			}
		}
		for dep, resolved := range deps {
			archive := resolved.ExportFile
			deps, err := linkdeps.FromArchive(ctx, archive)
			if err != nil {
				return fmt.Errorf("reading %s from %s[%s]: %w", linkdeps.Filename, dep, archive, err)
			}
			log.Trace().Str("import-path", dep).Msg("Processing " + linkdeps.Filename + " dependencies")
			for _, tDep := range deps.Dependencies() {
				if _, found := imports.PackageFile[tDep]; !found {
					log.Trace().Str("import-path", dep).Str("transitive", tDep).Str("inherited-from", depImportPath).Msg("Copying transitive " + linkdeps.Filename + " dependency")
					cmd.LinkDeps.Add(tDep, deps.Kind(tDep))
				}
			}

			if current, ok := imports.PackageFile[dep]; ok && (testMainTarget == "" || resolved.ForTest != testMainTarget || dep == testMainTarget || current == archive) {
				// Already part of natural dependencies, nothing to do...
				continue
			}
			log.Trace().Str("import-path", dep).Str("inherited-from", depImportPath).Str("archive", archive).Msg("Recording transitive dependency")
			imports.PackageFile[dep] = archive
			regUpdated = true
		}
	}

	if regUpdated {
		// Creating updated version of the importcfg file, with new dependencies
		if err := writeUpdatedImportConfig(log, imports, cmd.Flags.ImportCfg); err != nil {
			return fmt.Errorf("writing updated %q: %w", cmd.Flags.ImportCfg, err)
		}
	}

	return nil
}

func writeUpdatedImportConfig(log zerolog.Logger, reg importcfg.ImportConfig, filename string) (err error) {
	const dotOriginal = ".original"

	log.Trace().Str("path", filename).Msg("Backing up original file")
	if err := os.Rename(filename, filename+dotOriginal); err != nil {
		return fmt.Errorf("renaming to %q: %w", filepath.Base(filename)+dotOriginal, err)
	}

	log.Debug().Str("path", filename).Msg("Writing updated file")
	if err := reg.WriteFile(filename); err != nil {
		return fmt.Errorf("writing: %w", err)
	}

	return nil
}

func packageLoader(js *client.Client) config.PackageLoader {
	return func(ctx context.Context, dir string, patterns ...string) ([]*packages.Package, error) {
		return client.Request(ctx, js, pkgs.LoadRequest{Dir: dir, Patterns: patterns})
	}
}

// isStdlibCompilation reports whether the compilation at hand is of standard library packages,
// i.e. that all of its Go source files are under the $GOROOT/src directory of the toolchain that
// is running the compilation. The toolchain's $GOROOT is derived from the compiler binary path
// ($GOROOT/pkg/tool/$GOOS_$GOARCH/compile), which correctly handles downloaded toolchains
// (e.g. golang.org/toolchain@v0.0.1-goX.Y.Z...), as those may differ from the toolchain orchestrion
// itself was built with.
func isStdlibCompilation(cmd *proxy.CompileCommand) bool {
	toolPath := cmd.Args()[0]
	goRootSrc := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(toolPath))), "src") + string(os.PathSeparator)
	for _, file := range cmd.GoFiles() {
		if !strings.HasPrefix(file, goRootSrc) {
			return false
		}
	}
	return true
}
