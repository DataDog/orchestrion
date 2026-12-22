// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/orchestrion/internal/goflags/quoted"
	"golang.org/x/tools/go/packages"
)

type captureGoSettings struct {
	GOFLAGS  string
	GOOS     string
	GOARCH   string
	envFlags []string
}

func formatCaptureExecError(msg string, err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
		return fmt.Errorf("%s: %w\n%s", msg, err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return fmt.Errorf("%s: %w", msg, err)
}

func loadCaptureGoSettings(ctx context.Context, config packages.Config) (captureGoSettings, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOFLAGS", "GOOS", "GOARCH")
	cmd.Dir = config.Dir
	cmd.Env = captureCommandEnv(config)
	output, err := cmd.Output()
	if err != nil {
		return captureGoSettings{}, formatCaptureExecError("reading Go settings for archive capture", err)
	}
	var settings captureGoSettings
	if err := json.Unmarshal(output, &settings); err != nil {
		return captureGoSettings{}, fmt.Errorf("parsing Go settings for archive capture: %w", err)
	}
	if settings.GOFLAGS != "" {
		goFlags, err := quoted.Split(settings.GOFLAGS)
		if err != nil {
			return captureGoSettings{}, fmt.Errorf("parsing GOFLAGS for archive capture: %w", err)
		}
		settings.envFlags = goFlags
	}
	return settings, nil
}

// scopeCaptureConfigWithSettings keeps command-line compiler flags on the
// original root when capture changes the build target.
func scopeCaptureConfigWithSettings(config packages.Config, settings captureGoSettings, rootPath string) (packages.Config, captureGoSettings, error) {
	// Move compiler flags from GOFLAGS to the command line. Otherwise an
	// unscoped GOFLAGS value would still apply to each new command-line target.
	var buildFlags []string
	var keptEnvFlags []string
	for _, flag := range settings.envFlags {
		name, _, _ := splitCaptureFlag(flag)
		if isCaptureCompilerFlag(name) {
			buildFlags = append(buildFlags, flag)
		} else {
			keptEnvFlags = append(keptEnvFlags, flag)
		}
	}
	filtered, err := quoted.Join(keptEnvFlags)
	if err != nil {
		return config, captureGoSettings{}, fmt.Errorf("writing GOFLAGS for archive capture: %w", err)
	}
	settings.envFlags = keptEnvFlags
	config.Env = append(slices.Clone(captureCommandEnv(config)), "GOFLAGS="+filtered)
	config.BuildFlags = scopeCaptureCompilerFlags(append(buildFlags, config.BuildFlags...), rootPath, "", "")
	return config, settings, nil
}

// directArchiveConfig returns scoped settings and flags for building each
// archive without a main package.
func directArchiveConfig(ctx context.Context, config packages.Config, rootPath string, root *packages.Package) (packages.Config, []string, error) {
	settings, err := loadCaptureGoSettings(ctx, config)
	if err != nil {
		return config, nil, err
	}
	config, settings, err = scopeCaptureConfigWithSettings(config, settings, rootPath)
	if err != nil {
		return config, nil, err
	}
	allFlags := slices.Concat(settings.envFlags, config.BuildFlags)
	if buildFlagsHaveCoverage(allFlags) && captureFlagValue(allFlags, "-coverpkg") == "" {
		// Without -coverpkg, `go build -cover <target>` covers the command-line
		// target and packages in the main module, not external dependencies.
		// Freeze that selection before rebuilding dependencies individually as
		// command-line targets.
		if coverPkgs := defaultCaptureCoverPkgs(rootPath, root); len(coverPkgs) > 0 {
			coverFlag := "-coverpkg=" + strings.Join(coverPkgs, ",")
			config.BuildFlags = append(slices.Clone(config.BuildFlags), coverFlag)
			allFlags = append(allFlags, coverFlag)
		}
	}
	mode := captureBuildMode(allFlags)
	compiler := captureFlagValue(allFlags, "-compiler")
	flags := stripCaptureConflictingFlags(config.BuildFlags)
	switch mode {
	case "exe", "c-archive", "c-shared", "plugin", "shared":
		// Archive mode accepts library targets and does not add its own code
		// generation flags. Keep the compiler and assembler settings of the
		// original mode, even when its link step cannot build a library.
		flags = append(flags, "-buildmode=archive")
		if enabled, _ := strconv.ParseBool(captureFlagValue(allFlags, "-linkshared")); enabled {
			// Go applies the -linkshared code generation flags itself.
			break
		}
		if compiler == "gccgo" && mode != "exe" {
			flags = scopeCaptureCompilerFlags(flags, rootPath, "-gccgoflags", "-fPIC")
		} else if codegen := gcArchiveCodegen(mode, settings.GOOS, settings.GOARCH); codegen != "" {
			flags = scopeCaptureCompilerFlags(flags, rootPath, "-gcflags", codegen)
			flags = scopeCaptureCompilerFlags(flags, rootPath, "-asmflags", codegen)
		}
	}
	return config, flags, nil
}

// defaultCaptureCoverPkgs mirrors cmd/go/internal/load/pkg.go
// PrepareForCoverageBuild when -cover is enabled without -coverpkg: cover the
// command-line target and every package in the main module.
func defaultCaptureCoverPkgs(rootPath string, root *packages.Package) []string {
	var coverPkgs []string
	if rootPath != "" && rootPath != "unsafe" {
		coverPkgs = append(coverPkgs, rootPath)
	}
	if root != nil {
		for _, pkg := range collectPackages([]*packages.Package{root}) {
			if pkg.PkgPath == "" || pkg.PkgPath == "unsafe" {
				continue
			}
			if pkg.Module != nil && pkg.Module.Main {
				coverPkgs = append(coverPkgs, pkg.PkgPath)
			}
		}
	}
	slices.Sort(coverPkgs)
	return slices.Compact(coverPkgs)
}

// gcArchiveCodegen mirrors cmd/go/internal/work/init.go buildModeInit code
// generation flags for modes that cannot write library archives with go build -o.
func gcArchiveCodegen(mode string, goos string, goarch string) string {
	switch mode {
	case "shared", "plugin":
		return "-dynlink"
	case "c-shared":
		switch goos {
		case "linux", "android", "freebsd":
			return "-shared"
		}
	case "c-archive":
		switch goos {
		case "darwin", "ios":
			if goarch == "arm64" {
				return "-shared"
			}
		case "dragonfly", "freebsd", "illumos", "linux", "netbsd", "openbsd", "solaris":
			return "-shared"
		}
	}
	return ""
}

func isCaptureCompilerFlag(name string) bool {
	return name == "-gcflags" || name == "-asmflags" || name == "-gccgoflags"
}

func stripCaptureCoverageFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		name, _, assigned := splitCaptureFlag(flags[i])
		switch name {
		case "-cover":
			continue
		case "-covermode", "-coverpkg":
			if !assigned && i+1 < len(flags) {
				i++
			}
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

// stripCaptureCoverageConfigWithSettings removes coverage flags from both
// BuildFlags and GOFLAGS when no package in the resolved closure is covered.
func stripCaptureCoverageConfigWithSettings(config packages.Config, settings captureGoSettings) (packages.Config, captureGoSettings, error) {
	config.BuildFlags = stripCaptureCoverageFlags(config.BuildFlags)
	filtered := stripCaptureCoverageFlags(settings.envFlags)
	if len(filtered) == len(settings.envFlags) {
		return config, settings, nil
	}
	joined, err := quoted.Join(filtered)
	if err != nil {
		return config, settings, fmt.Errorf("writing GOFLAGS for archive capture: %w", err)
	}
	settings.envFlags = filtered
	config.Env = append(slices.Clone(captureCommandEnv(config)), "GOFLAGS="+joined)
	return config, settings, nil
}

func splitCaptureFlag(flag string) (name string, value string, assigned bool) {
	name, value, assigned = strings.Cut(flag, "=")
	if strings.HasPrefix(name, "--") {
		name = name[1:]
	}
	return
}

func captureFlagValue(flags []string, flagName string) string {
	var result string
	for i := 0; i < len(flags); i++ {
		name, value, assigned := splitCaptureFlag(flags[i])
		if name != flagName {
			continue
		}
		if assigned {
			result = value
		} else if flagName == "-linkshared" {
			result = "true"
		} else if i+1 < len(flags) {
			i++
			result = flags[i]
		}
	}
	return result
}

func scopeCaptureCompilerFlags(flags []string, rootPath string, codegenFlag string, codegen string) []string {
	out := make([]string, 0, len(flags)+1)
	if codegen != "" {
		out = append(out, codegenFlag+"=all="+codegen)
	}
	for i := 0; i < len(flags); i++ {
		name, value, assigned := splitCaptureFlag(flags[i])
		if !isCaptureCompilerFlag(name) || (!assigned && i+1 == len(flags)) {
			out = append(out, flags[i])
			continue
		}
		if !assigned {
			i++
			value = flags[i]
		}
		value = strings.TrimSpace(value)
		pattern, args, scoped := strings.Cut(value, "=")
		if !scoped || strings.HasPrefix(value, "-") {
			pattern, args = rootPath, value
		}
		if name == codegenFlag {
			args = codegen + " " + args
		}
		out = append(out, name+"="+pattern+"="+args)
	}
	return out
}

func captureCommandEnv(config packages.Config) []string {
	// Set PWD explicitly so symlink paths match go/packages overlays.
	env := config.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	if config.Dir != "" {
		env = append(append([]string(nil), env...), "PWD="+config.Dir)
	}
	return env
}
