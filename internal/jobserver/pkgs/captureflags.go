// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

// scopeCaptureConfig keeps command-line compiler flags on the original root
// when capture changes the build target.
func scopeCaptureConfig(ctx context.Context, config packages.Config, rootPath string) (packages.Config, captureGoSettings, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOFLAGS", "GOOS", "GOARCH")
	cmd.Dir = config.Dir
	cmd.Env = captureCommandEnv(config)
	output, err := cmd.Output()
	if err != nil {
		return config, captureGoSettings{}, fmt.Errorf("reading Go settings for archive capture: %w", err)
	}
	var settings captureGoSettings
	if err := json.Unmarshal(output, &settings); err != nil {
		return config, captureGoSettings{}, fmt.Errorf("parsing Go settings for archive capture: %w", err)
	}
	goFlags, err := quoted.Split(settings.GOFLAGS)
	if err != nil {
		return config, captureGoSettings{}, fmt.Errorf("parsing GOFLAGS for archive capture: %w", err)
	}

	// Move compiler flags from GOFLAGS to the command line. Otherwise an
	// unscoped GOFLAGS value would still apply to each new command-line target.
	var buildFlags []string
	for _, flag := range goFlags {
		name, _, _ := splitCaptureFlag(flag)
		if isCaptureCompilerFlag(name) {
			buildFlags = append(buildFlags, flag)
		} else {
			settings.envFlags = append(settings.envFlags, flag)
		}
	}
	filtered, err := quoted.Join(settings.envFlags)
	if err != nil {
		return config, captureGoSettings{}, fmt.Errorf("writing GOFLAGS for archive capture: %w", err)
	}
	config.Env = append(cmd.Env, "GOFLAGS="+filtered)
	config.BuildFlags = scopeCaptureCompilerFlags(append(buildFlags, config.BuildFlags...), rootPath, "", "")
	return config, settings, nil
}

// directArchiveConfig returns scoped settings and flags for building each
// archive without a main package.
func directArchiveConfig(ctx context.Context, config packages.Config, rootPath string) (packages.Config, []string, error) {
	config, settings, err := scopeCaptureConfig(ctx, config, rootPath)
	if err != nil {
		return config, nil, err
	}
	allFlags := append(settings.envFlags, config.BuildFlags...)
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

// gcArchiveCodegen mirrors cmd/go's code generation flags for modes that
// cannot write library archives with go build -o.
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

// stripCaptureCoverageConfig removes coverage flags from both BuildFlags and
// GOFLAGS when no package in the resolved closure is covered.
func stripCaptureCoverageConfig(ctx context.Context, config packages.Config) (packages.Config, error) {
	config.BuildFlags = stripCaptureCoverageFlags(config.BuildFlags)
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOFLAGS")
	cmd.Dir = config.Dir
	cmd.Env = captureCommandEnv(config)
	output, err := cmd.Output()
	if err != nil {
		return config, fmt.Errorf("reading GOFLAGS for archive capture: %w", err)
	}
	var settings struct {
		GOFLAGS string
	}
	if err := json.Unmarshal(output, &settings); err != nil {
		return config, fmt.Errorf("parsing GOFLAGS for archive capture: %w", err)
	}
	if settings.GOFLAGS == "" {
		return config, nil
	}
	goFlags, err := quoted.Split(settings.GOFLAGS)
	if err != nil {
		return config, fmt.Errorf("splitting GOFLAGS for archive capture: %w", err)
	}
	filtered := stripCaptureCoverageFlags(goFlags)
	if len(filtered) == len(goFlags) {
		return config, nil
	}
	joined, err := quoted.Join(filtered)
	if err != nil {
		return config, fmt.Errorf("writing GOFLAGS for archive capture: %w", err)
	}
	config.Env = append(cmd.Env, "GOFLAGS="+joined)
	return config, nil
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
