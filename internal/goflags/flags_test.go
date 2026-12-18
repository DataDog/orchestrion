// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package goflags

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/DataDog/orchestrion/internal/goenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrim(t *testing.T) {
	for name, tc := range map[string]struct {
		flags  CommandFlags
		remove []string
	}{
		"not found": {
			flags: CommandFlags{
				Long:  map[string]string{"-long1": "long1val"},
				Short: map[string]struct{}{"-short1": {}},
			},
			remove: []string{"-notfound"},
		},
		"found": {
			flags: CommandFlags{
				Long:  map[string]string{"-long1": "long1val", "-long2": "long2val"},
				Short: map[string]struct{}{"-short1": {}, "-short2": {}},
			},
			remove: []string{"-short1", "-long1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			flags := tc.flags.Except(tc.remove...)
			for _, flag := range tc.remove {
				require.NotContains(t, flags.Long, flag)
				require.NotContains(t, flags.Short, flag)
			}
		})
	}
}

func TestInferredTestCoverageScope(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/coverage\n\ngo 1.25\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "tested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tested", "tested.go"), []byte("package tested\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tested", "tested_test.go"), []byte("package tested\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "external"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "external", "external.go"), []byte("package external\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "external", "external_test.go"), []byte("package external_test\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "withouttests"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "withouttests", "withouttests.go"), []byte("package withouttests\n"), 0o644))
	t.Setenv("GOFLAGS", "")

	flags, err := ParseCommandFlags(context.Background(), dir, []string{"test", "-coverprofile=coverage.out", "./..."})
	require.NoError(t, err)
	assert.True(t, flags.TestCoverpkgInferred)
	assert.Equal(t, []string{"example.com/coverage/withouttests"}, flags.TestPackagesWithoutTests)

	copy := flags.Except("-cover")
	assert.True(t, copy.TestCoverpkgInferred)
	assert.Equal(t, flags.TestPackagesWithoutTests, copy.TestPackagesWithoutTests)
	copy.TestPackagesWithoutTests[0] = "changed"
	assert.Equal(t, "example.com/coverage/withouttests", flags.TestPackagesWithoutTests[0])

	explicit, err := ParseCommandFlags(context.Background(), dir, []string{"test", "-coverpkg=./...", "./..."})
	require.NoError(t, err)
	assert.False(t, explicit.TestCoverpkgInferred)
	assert.Empty(t, explicit.TestPackagesWithoutTests)

	run, err := ParseCommandFlags(context.Background(), dir, []string{"run", "-cover", "./tested"})
	require.NoError(t, err)
	assert.False(t, run.TestCoverpkgInferred)
	assert.Empty(t, run.TestPackagesWithoutTests)
}

func TestSlicePlacesCoverFalseAfterOptions(t *testing.T) {
	flags := CommandFlags{
		Long: map[string]string{
			"-cover":     "false",
			"-covermode": "atomic",
			"-coverpkg":  "./...",
		},
	}

	result := flags.Slice()
	coverFalse := slices.Index(result, "-cover=false")
	require.NotEqual(t, -1, coverFalse)
	assert.Less(t, slices.Index(result, "-covermode=atomic"), coverFalse)
	assert.Less(t, slices.Index(result, "-coverpkg=./..."), coverFalse)
}

func TestParse(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	thisDir := filepath.Dir(thisFile)

	goVersion, err := goenv.GOVERSION(thisDir)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		flags    []string
		goflags  string
		expected CommandFlags
		// If true, do not override the shortFlags and logFlags internals, instead use the standard values.
		useStdFlags bool
	}{
		"short": {
			flags:    []string{"run", "-short1", "--short2"},
			expected: CommandFlags{Short: map[string]struct{}{"-short1": {}, "-short2": {}}},
		},
		"long": {
			flags:    []string{"run", "-long1", "longval1", "--long2", "longval2"},
			expected: CommandFlags{Long: map[string]string{"-long1": "longval1", "-long2": "longval2"}},
		},
		"long-assigned": {
			flags:    []string{"run", "-long1=longval1", "--long2=longval2"},
			expected: CommandFlags{Long: map[string]string{"-long1": "longval1", "-long2": "longval2"}},
		},
		"long-mixed": {
			flags:    []string{"run", "-long1=longval1", "-long2", "longval2"},
			expected: CommandFlags{Long: map[string]string{"-long1": "longval1", "-long2": "longval2"}},
		},
		"special": {
			flags: []string{"run", "-gcflags", "-N -l -other", "-ldflags", "-extldflags '-lm -lstdc++ -static'"},
			expected: CommandFlags{
				Long: map[string]string{"-gcflags": "-N -l -other", "-ldflags": "-extldflags '-lm -lstdc++ -static'"},
			},
		},
		"combined": {
			flags: []string{"run", "-short1", "-gcflags", "-N -l -other", "-ldflags", "-extldflags '-lm -lstdc++ -static'", "-long1=longval1", "-short2", "-long2", "longval2"},
			expected: CommandFlags{
				Long:  map[string]string{"-gcflags": "-N -l -other", "-ldflags": "-extldflags '-lm -lstdc++ -static'", "-long1": "longval1", "-long2": "longval2"},
				Short: map[string]struct{}{"-short1": {}, "-short2": {}},
			},
		},
		"combined-and-unknown": {
			flags: []string{"run", "-unknown1", "-short1", "-long1=longval1", "-unknown2", "-short2", "-long2", "longval2", "unknown3"},
			expected: CommandFlags{
				Long:  map[string]string{"-long1": "longval1", "-long2": "longval2"},
				Short: map[string]struct{}{"-short1": {}, "-short2": {}},
			},
		},
		"cover": {
			flags: []string{"run", "-cover", "-covermode=atomic"},
			expected: CommandFlags{
				Long:  map[string]string{"-covermode": "atomic", "-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short: map[string]struct{}{"-cover": {}},
			},
		},
		"covermode": {
			flags: []string{"run", "-covermode=count"},
			expected: CommandFlags{
				Long:  map[string]string{"-covermode": "count", "-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short: map[string]struct{}{"-cover": {}},
			},
		},
		"cover-with-coverpkg": {
			flags:   []string{"run", "-cover", "-covermode=atomic", "--", "-some.go"},
			goflags: "-coverpkg=std,./...",
			expected: CommandFlags{
				Long:  map[string]string{"-covermode": "atomic", "-coverpkg": "std,github.com/DataDog/orchestrion/internal/goflags,github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
		},
		"cover-dash-c-after-command": {
			flags: []string{"test", "-C", "quoted", "-coverprofile=coverage.out", "."},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"cover-dash-c-assigned": {
			flags: []string{"-C=quoted", "test", "-coverprofile=coverage.out", "."},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"cover-double-dash-c-assigned": {
			flags: []string{"--C=quoted", "test", "-coverprofile=coverage.out", "."},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"goflags": {
			flags:   []string{"run", "."},
			goflags: "-cover -covermode=atomic -tags=integration '-toolexec=foo bar'",
			expected: CommandFlags{
				Long:  map[string]string{"-covermode": "atomic", "-coverpkg": "github.com/DataDog/orchestrion/internal/goflags", "-tags": "integration", "-toolexec": "foo bar"},
				Short: map[string]struct{}{"-cover": {}},
			},
		},
		"coverprofile-implies-cover": {
			// `-coverprofile` is not a build flag (it must not be forwarded to child builds), but it implies
			// coverage instrumentation is enabled, so child builds must apply it to the same packages.
			flags: []string{"test", "-coverprofile=coverage.out", "./..."},
			expected: CommandFlags{
				Long: map[string]string{
					"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags,github.com/DataDog/orchestrion/internal/goflags/quoted",
				},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"test-coverprofile-implies-cover": {
			// The Go CLI accepts test flags with a `test.` prefix, too.
			flags: []string{"test", "-test.coverprofile", "coverage.out", "."},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-test.coverprofile", "coverage.out"},
			},
			useStdFlags: true,
		},
		"assigned-cover-true": {
			flags: []string{"test", "-cover=true", "./quoted"},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"covermode-then-cover-false": {
			flags: []string{"test", "-covermode=atomic", "-cover=false", "./quoted"},
			expected: CommandFlags{
				Long: map[string]string{"-cover": "false", "-covermode": "atomic"},
			},
			useStdFlags: true,
		},
		"cover-false-then-covermode": {
			flags: []string{"test", "-cover=false", "-covermode=atomic", "./quoted"},
			expected: CommandFlags{
				Long: map[string]string{
					"-covermode": "atomic",
					"-coverpkg":  "github.com/DataDog/orchestrion/internal/goflags/quoted",
				},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"coverprofile-then-cover-false": {
			flags: []string{"test", "-coverprofile=coverage.out", "-cover=false", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-cover": "false"},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"cover-false-then-coverprofile": {
			flags: []string{"test", "-cover=false", "-coverprofile=coverage.out", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"coverpkg-then-cover-false": {
			flags: []string{"test", "-coverpkg=./quoted", "-cover=false", "."},
			expected: CommandFlags{
				Long: map[string]string{"-cover": "false", "-coverpkg": "./quoted"},
			},
			useStdFlags: true,
		},
		"cover-false-then-coverpkg": {
			flags: []string{"test", "-cover=false", "-coverpkg=./quoted", "."},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"valueless-unknown-flag-keeps-positional": {
			// `-v` accepts no value, so `./quoted` is a positional argument (and hence, the only package
			// coverage must be applied to).
			flags: []string{"test", "-coverprofile=coverage.out", "-v", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-v"},
			},
			useStdFlags: true,
		},
		"unknown-assigned-flag-ends-package-list": {
			// cmd/go treats an unknown assigned flag as the start of test-binary arguments, so the
			// package-like argument that follows is not a package pattern.
			flags: []string{"test", "-coverprofile=coverage.out", "-custom=value", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-custom=value"},
			},
			useStdFlags: true,
		},
		"assigned-known-test-flag-keeps-positional": {
			flags: []string{"test", "-coverprofile=coverage.out", "-run=TestFoo", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-run=TestFoo"},
			},
			useStdFlags: true,
		},
		"test-prefix-does-not-apply-to-command-flags": {
			// cmd/go only accepts the `test.` prefix for flags forwarded to the test binary.
			// `-test.tags` is therefore unknown and ends the package list.
			flags: []string{"test", "-coverprofile=coverage.out", "-test.tags=value", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-test.tags=value"},
			},
			useStdFlags: true,
		},
		"value-accepting-test-flag-consumes-value": {
			// `-run` accepts a value, so `TestFoo` is not a positional argument.
			flags: []string{"test", "-cover", "-run", "TestFoo", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-run", "TestFoo"},
			},
			useStdFlags: true,
		},
		"test-flag-consumes-dash-prefixed-value": {
			// Registered non-boolean flags consume the next argument even when it begins with a hyphen.
			flags: []string{"test", "-coverprofile=coverage.out", "-run", "-TestFoo", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-run", "-TestFoo"},
			},
			useStdFlags: true,
		},
		"dash-prefixed-value-is-not-another-build-flag": {
			flags: []string{"test", "-coverprofile=coverage.out", "-run", "-race", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-run", "-race"},
			},
			useStdFlags: true,
		},
		"assigned-boolean-build-flag": {
			flags: []string{"test", "-coverprofile=coverage.out", "-race=true", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}, "-race": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"assigned-boolean-overrides-goflags": {
			flags:   []string{"test", "-coverprofile=coverage.out", "-race=false", "./quoted"},
			goflags: "-race",
			expected: CommandFlags{
				Long: map[string]string{
					"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted",
					"-race":     "false",
				},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"bare-boolean-overrides-assigned-goflags": {
			flags:   []string{"test", "-coverprofile=coverage.out", "-race", "./quoted"},
			goflags: "-race=false",
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}, "-race": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"package-patterns-are-a-contiguous-run": {
			// The Go CLI stops accepting package patterns once a flag follows them, so `./quoted` is an
			// argument destined to the test binary here, and not a package pattern.
			flags: []string{"test", "-coverprofile=coverage.out", ".", "-v", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out", "-v"},
			},
			useStdFlags: true,
		},
		"literal-test-argument-terminates-parsing": {
			// A literal argument after the package list has ended causes cmd/go to pass the entire
			// remainder to the test binary, including flags it would otherwise recognize.
			flags: []string{"test", "./quoted", "-v", "custom", "-coverprofile=coverage.out"},
			expected: CommandFlags{
				Unknown: []string{"-v"},
			},
			useStdFlags: true,
		},
		"non-test-command-stops-parsing-after-package": {
			flags: []string{"run", "-cover", "./quoted", "-race"},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"go-run-program-argument-is-not-a-package": {
			flags: []string{"run", "-cover", "./quoted", "argument", "-race"},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"go-run-terminator-preserves-program-arguments": {
			flags: []string{"run", "-cover", "--", "./quoted", "argument"},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"go-run-versioned-package-skips-coverpkg-inference": {
			flags: []string{"run", "-cover", "example.com/tool@latest"},
			expected: CommandFlags{
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"coverprofile-is-ignored-outside-go-test": {
			// The Go CLI silently ignores flags from $GOFLAGS that the command at hand does not accept, so
			// `go build` does not enable coverage here; and neither must child builds.
			flags:   []string{"build", "./quoted"},
			goflags: "-coverprofile=coverage.out",
			expected: CommandFlags{
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"goflags-entry-does-not-consume-command-line-package": {
			// `-run` is valid in GOFLAGS because another go command accepts it, but `go build` ignores it.
			// Its missing value must therefore not consume the first command-line package pattern.
			flags:   []string{"build", "./quoted"},
			goflags: "-cover -run",
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-run"},
			},
			useStdFlags: true,
		},
		"unsupported-command-ignores-cover-goflags": {
			flags:   []string{"vet", "./quoted"},
			goflags: "-cover -covermode=atomic -coverpkg=./...",
			expected: CommandFlags{
				Unknown: []string{"-cover", "-covermode=atomic", "-coverpkg=./..."},
			},
			useStdFlags: true,
		},
		"go-test-ignores-patterns-after-terminator": {
			// `go test` never accepts package patterns after the "--" marker; everything that follows is
			// destined to the test binary, and coverage hence applies to the working directory's package.
			flags: []string{"test", "-coverprofile=coverage.out", "--", "./quoted"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
		"args-terminates-parsing": {
			// Everything after `-args` is destined to the test binary.
			flags: []string{"test", "-cover", "-args", "./quoted", "-some-flag"},
			expected: CommandFlags{
				// No package pattern was provided, so coverage applies to the package in the working directory.
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"bare-buildvcs-accepts-no-value": {
			// `-buildvcs` accepts an optional value, so `./quoted` is a package pattern, and not the flag's
			// value.
			flags: []string{"test", "-cover", "-buildvcs", "./quoted"},
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}, "-buildvcs": {}},
			},
			useStdFlags: true,
		},
		"assigned-buildvcs-keeps-its-value": {
			flags: []string{"test", "-cover", "-buildvcs=false", "./quoted"},
			expected: CommandFlags{
				Long: map[string]string{
					"-buildvcs": "false",
					"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted",
				},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"assigned-buildvcs-overrides-bare-goflags": {
			flags:   []string{"test", "-cover", "-buildvcs=false", "./quoted"},
			goflags: "-buildvcs",
			expected: CommandFlags{
				Long: map[string]string{
					"-buildvcs": "false",
					"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted",
				},
				Short: map[string]struct{}{"-cover": {}},
			},
			useStdFlags: true,
		},
		"bare-buildvcs-overrides-assigned-goflags": {
			flags:   []string{"test", "-cover", "-buildvcs", "./quoted"},
			goflags: "-buildvcs=false",
			expected: CommandFlags{
				Long:  map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short: map[string]struct{}{"-cover": {}, "-buildvcs": {}},
			},
			useStdFlags: true,
		},
		"trailing-flag-without-value": {
			// A value-accepting flag with no value is invalid; the Go CLI reports the error in its canonical
			// way, and we must not panic trying to read the missing value.
			flags: []string{"test", "-cover", "./quoted", "-tags"},
			expected: CommandFlags{
				Long:    map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-tags"},
			},
			useStdFlags: true,
		},
		"coverpkg-relative-with-goflags": {
			flags:   []string{"test", "./...", "-timeout", "30m", "-cover", "-covermode=atomic", "-coverprofile=coverage.out", "-coverpkg", "./..."},
			goflags: `"-toolexec=orchestrion toolexec"`,
			expected: CommandFlags{
				Long: map[string]string{
					"-covermode": "atomic",
					"-coverpkg":  "github.com/DataDog/orchestrion/internal/goflags,github.com/DataDog/orchestrion/internal/goflags/quoted",
					"-toolexec":  "orchestrion toolexec",
				},
				Short:   map[string]struct{}{"-cover": {}},
				Unknown: []string{"-timeout", "30m", "-coverprofile=coverage.out"},
			},
			useStdFlags: true,
		},
	} {
		// Make sure the expected outcomes are non-nil, makes it easier to validate afterwards.
		if tc.expected.Short == nil {
			tc.expected.Short = make(map[string]struct{})
		}
		if tc.expected.Long == nil {
			tc.expected.Long = make(map[string]string)
		}

		t.Run(name, func(t *testing.T) {
			if !tc.useStdFlags {
				defer restore(shortFlags, longFlags)
				shortFlags = tc.expected.Short
				longFlags = make(map[string]struct{}, len(tc.expected.Long))
				for flag := range tc.expected.Long {
					longFlags[flag] = struct{}{}
				}
			}

			t.Setenv("GOFLAGS", tc.goflags)
			flags, err := ParseCommandFlags(context.Background(), thisDir, tc.flags)
			require.NoError(t, err)

			if flags.Short == nil {
				flags.Short = make(map[string]struct{})
			}
			assert.True(t, reflect.DeepEqual(tc.expected.Short, flags.Short), "expected:\n%#v\nactual:\n%#v", tc.expected.Short, flags.Short)

			if flags.Long == nil {
				flags.Long = make(map[string]string)
			}
			assert.True(t, reflect.DeepEqual(tc.expected.Long, flags.Long), "expected:\n%#v\nactual:\n%#v", tc.expected.Long, flags.Long)

			if tc.expected.Unknown != nil {
				assert.Equal(t, tc.expected.Unknown, flags.Unknown)
			}

			// Flags that are not build flags must never be forwarded to child commands.
			for _, flag := range flags.Slice() {
				name, _, _ := strings.Cut(flag, "=")
				assert.False(t, impliesCover(name), "flag %q must not be forwarded to child commands", flag)
				assert.False(t, isValueless(name, goVersion), "flag %q must not be forwarded to child commands", flag)
			}
		})
	}
}

func TestRunTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		args     []string
		expected []string
	}{
		"empty": {},
		"package": {
			args:     []string{"./cmd", "argument", "-flag"},
			expected: []string{"./cmd"},
		},
		"go files": {
			args:     []string{"main.go", "extra.go", "argument", "-flag"},
			expected: []string{"main.go", "extra.go"},
		},
		"go files only": {
			args:     []string{"main.go", "extra.go"},
			expected: []string{"main.go", "extra.go"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, runTarget(tc.args))
		})
	}
}

func TestUsesOutsideModuleMode(t *testing.T) {
	for name, tc := range map[string]struct {
		args     []string
		expected bool
	}{
		"versioned package": {args: []string{"example.com/tool@latest"}, expected: true},
		"local import":      {args: []string{"./tool@latest"}},
		"absolute path":     {args: []string{filepath.Join(t.TempDir(), "tool@latest")}},
		"go file":           {args: []string{"tool@latest.go"}},
		"unversioned":       {args: []string{"example.com/tool"}},
		"flag":              {args: []string{"-tool@latest"}},
		"empty":             {},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, usesOutsideModuleMode(tc.args))
		})
	}
}

func TestResolveLeadingChdir(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	thisDir := filepath.Dir(thisFile)
	t.Chdir(thisDir)
	quotedDir := filepath.Join(thisDir, "quoted")

	for name, tc := range map[string]struct {
		wd               string
		args             []string
		expectedDir      string
		expectedArgs     []string
		expectedToChange bool
	}{
		"before command": {
			wd:               thisDir,
			args:             []string{"-C", "quoted", "test", "./..."},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test", "./..."},
			expectedToChange: true,
		},
		"after command": {
			wd:               thisDir,
			args:             []string{"test", "--C", "quoted", "./..."},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test", "./..."},
			expectedToChange: true,
		},
		"single-dash assigned": {
			wd:               thisDir,
			args:             []string{"-C=quoted", "test"},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test"},
			expectedToChange: true,
		},
		"double-dash assigned": {
			wd:               thisDir,
			args:             []string{"--C=quoted", "test"},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test"},
			expectedToChange: true,
		},
		"after command group": {
			wd:               thisDir,
			args:             []string{"mod", "-C", "quoted", "tidy"},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"mod", "tidy"},
			expectedToChange: true,
		},
		"after grouped subcommand": {
			wd:               thisDir,
			args:             []string{"mod", "tidy", "-C=quoted"},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"mod", "tidy"},
			expectedToChange: true,
		},
		"blank working directory": {
			args:             []string{"-C", "quoted", "test"},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test"},
			expectedToChange: true,
		},
		"absolute directory": {
			wd:               filepath.Dir(thisDir),
			args:             []string{"test", "-C=" + quotedDir},
			expectedDir:      quotedDir,
			expectedArgs:     []string{"test"},
			expectedToChange: true,
		},
		"missing value": {
			wd:           thisDir,
			args:         []string{"test", "-C"},
			expectedDir:  thisDir,
			expectedArgs: []string{"test", "-C"},
		},
		"after positional argument": {
			wd:           thisDir,
			args:         []string{"test", "./...", "-C", "quoted"},
			expectedDir:  thisDir,
			expectedArgs: []string{"test", "./...", "-C", "quoted"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, args, changed, err := resolveLeadingChdir(tc.wd, tc.args)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedDir, dir)
			assert.Equal(t, tc.expectedArgs, args)
			assert.Equal(t, tc.expectedToChange, changed)
		})
	}
}

func TestParseArtifactsByGoVersion(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	thisDir := filepath.Dir(thisFile)
	t.Setenv("GOFLAGS", "")

	for name, tc := range map[string]struct {
		goVersion string
		expected  CommandFlags
	}{
		"go1.25": {
			goVersion: "go1.25.0",
			expected: CommandFlags{
				Long:                 map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags"},
				Short:                map[string]struct{}{"-cover": {}},
				Unknown:              []string{"-coverprofile=coverage.out", "-artifacts", "./quoted"},
				TestCoverpkgInferred: true,
			},
		},
		"go1.26": {
			goVersion: "go1.26.0",
			expected: CommandFlags{
				Long:                 map[string]string{"-coverpkg": "github.com/DataDog/orchestrion/internal/goflags/quoted"},
				Short:                map[string]struct{}{"-cover": {}},
				Unknown:              []string{"-coverprofile=coverage.out", "-artifacts"},
				TestCoverpkgInferred: true,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			flags, err := parseCommandFlags(
				context.Background(),
				thisDir,
				[]string{"test", "-coverprofile=coverage.out", "-artifacts", "./quoted"},
				tc.goVersion,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, flags)
		})
	}
}

func TestParseGoFiles(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	wd := t.TempDir()
	absFile := filepath.Join(t.TempDir(), "abs_test.go")

	for name, tc := range map[string]struct {
		args     []string
		expected []string
	}{
		"test file list": {
			args:     []string{"test", "-v", "sample.go", "sample_test.go", "-run", "TestX"},
			expected: []string{filepath.Join(wd, "sample.go"), filepath.Join(wd, "sample_test.go")},
		},
		"absolute file": {
			args:     []string{"test", absFile},
			expected: []string{absFile},
		},
		"build file list": {
			args:     []string{"build", "main.go"},
			expected: []string{filepath.Join(wd, "main.go")},
		},
		"package pattern": {
			args: []string{"test", "./..."},
		},
		"mixed arguments": {
			args: []string{"test", "sample_test.go", "./pkg"},
		},
		"no arguments": {
			args: []string{"test"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			flags, err := parseCommandFlags(context.Background(), wd, tc.args, "go1.27.0")
			require.NoError(t, err)
			assert.Equal(t, tc.expected, flags.GoFiles)
			assert.Equal(t, tc.expected, flags.Except("-v").GoFiles)
		})
	}
}

func TestTestFlagSupported(t *testing.T) {
	for name, tc := range map[string]struct {
		goVersion string
		expected  bool
	}{
		"go1.25":              {goVersion: "go1.25.0"},
		"go1.25 experiment":   {goVersion: "go1.25.0-X:jsonv2"},
		"go1.26 release":      {goVersion: "go1.26.0", expected: true},
		"go1.26 candidate":    {goVersion: "go1.26rc1", expected: true},
		"development version": {goVersion: "devel go1.27-abcdef", expected: true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, testFlagSupported("-artifacts", tc.goVersion))
		})
	}
}

func TestTestFlagArity(t *testing.T) {
	const goVersion = "go1.26.0"

	for name := range longFlags {
		known, takesValue := testFlagTakesValue(name, goVersion)
		assert.True(t, known, "%s must be recognized", name)
		assert.Equal(t, !isOptionalValue(name), takesValue, "%s has incorrect arity", name)
	}
	for name := range shortFlags {
		known, takesValue := testFlagTakesValue(name, goVersion)
		assert.True(t, known, "%s must be recognized", name)
		assert.False(t, takesValue, "%s must not consume a value", name)
	}
	for name := range valuelessFlags {
		known, takesValue := testFlagTakesValue(name, goVersion)
		assert.True(t, known, "%s must be recognized", name)
		assert.False(t, takesValue, "%s must not consume a value", name)
	}
	for name := range testValueFlags {
		known, takesValue := testFlagTakesValue(name, goVersion)
		assert.True(t, known, "%s must be recognized", name)
		assert.True(t, takesValue, "%s must consume a value", name)
	}
	for name := range coverImplyingFlags {
		known, takesValue := testFlagTakesValue(name, goVersion)
		assert.True(t, known, "%s must be recognized", name)
		assert.True(t, takesValue, "%s must consume a value", name)
	}
}

func TestCanonicalTestFlag(t *testing.T) {
	expected := map[string]struct{}{
		"-artifacts":            {},
		"-bench":                {},
		"-benchmem":             {},
		"-benchtime":            {},
		"-blockprofile":         {},
		"-blockprofilerate":     {},
		"-count":                {},
		"-coverprofile":         {},
		"-cpu":                  {},
		"-cpuprofile":           {},
		"-failfast":             {},
		"-fullpath":             {},
		"-fuzz":                 {},
		"-fuzzminimizetime":     {},
		"-fuzztime":             {},
		"-list":                 {},
		"-memprofile":           {},
		"-memprofilerate":       {},
		"-mutexprofile":         {},
		"-mutexprofilefraction": {},
		"-outputdir":            {},
		"-parallel":             {},
		"-run":                  {},
		"-short":                {},
		"-shuffle":              {},
		"-skip":                 {},
		"-timeout":              {},
		"-trace":                {},
		"-v":                    {},
	}

	actual := make(map[string]struct{}, len(expected))
	for _, flags := range []map[string]struct{}{valuelessFlags, testValueFlags, coverImplyingFlags} {
		for name := range flags {
			prefixed := "-test." + strings.TrimPrefix(name, "-")
			if canonicalTestFlag(prefixed) == name {
				actual[name] = struct{}{}
			}
		}
	}
	assert.Equal(t, expected, actual)
}

func restore(short map[string]struct{}, long map[string]struct{}) {
	shortFlags = short
	longFlags = long
}
