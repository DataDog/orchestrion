// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"text/template"

	"github.com/DataDog/orchestrion/internal/gomod"
	"github.com/DataDog/orchestrion/internal/injector/config"
	"github.com/DataDog/orchestrion/internal/integrations"
	"github.com/DataDog/orchestrion/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"
)

// pinOrchestrion runs [PinOrchestrion] and retries when a module download
// fails with a transient network error. Fixture modules have no go.sum of
// their own, so the go command asks sum.golang.org and the module proxy for
// checksums and archives.
func pinOrchestrion(ctx context.Context, t *testing.T, opts Options) error {
	t.Helper()

	const attempts = 3
	var err error
	for attempt := range attempts {
		err = PinOrchestrion(ctx, opts)
		if err == nil || !transientModuleError(err.Error()) {
			return err
		}
		t.Logf("PinOrchestrion attempt %d failed with a transient network error, retrying", attempt+1)
	}
	return err
}

// transientModuleError reports whether the error text describes a temporary
// failure while downloading a module or verifying its checksum.
func transientModuleError(text string) bool {
	for _, s := range []string{
		"TLS handshake timeout",
		"i/o timeout",
		"Client.Timeout",
		"timeout awaiting response headers",
		"connection reset by peer",
		"connection refused",
		"temporary failure",
		"server misbehaving",
		"unexpected EOF",
		"502 Bad Gateway",
		"503 Service Unavailable",
	} {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

func TestPin(t *testing.T) {
	ctx := context.Background()
	if d, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d)
		defer cancel()
	}

	t.Run("simple", func(t *testing.T) {
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		var out, errOut bytes.Buffer
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: &out, ErrWriter: &errOut}))

		assert.FileExists(t, filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		assert.FileExists(t, filepath.Join(tmp, "go.sum"))

		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)

		rawTag, _ := version.TagInfo()
		assert.Contains(t, data.Require, gomod.Require{Path: "github.com/DataDog/orchestrion", Version: rawTag})

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)

		assert.Contains(t, string(content), "//go:generate")

		// Regression test for issue #760: dd-trace-go/orchestrion/all/v2 must
		// never be reported as an unnecessary import, and its own transitive
		// import resolution failures (which happen when its own
		// checkout-relative `replace` directives are mistakenly applied) must
		// never surface as a warning either.
		assert.Contains(t, string(content), integrations.DatadogTracerV2All)
		assert.NotContains(t, out.String(), "unnecessary import")
		assert.NotContains(t, errOut.String(), "note: keeping")
	})

	t.Run("upgrade:dd-trace-go", func(t *testing.T) {
		rawTag, _ := version.TagInfo()
		tmp := scaffold(t, map[string]string{
			"github.com/DataDog/orchestrion": rawTag,
			integrations.DatadogTracerV1:     "v1.73.2",
		})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "gopkg.in/DataDog/dd-trace-go.v1"
)
`), 0o644))
		// Artificial main.go to retain a reference to "gopkg.in/DataDog/dd-trace-go.v1"
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "main.go"), []byte(`package main

import (
	_ "gopkg.in/DataDog/dd-trace-go.v1"
)

func main() {}
`), 0o644))
		chdir(t, tmp)
		require.NoError(t, gomod.Run(ctx, "tidy", filepath.Join(tmp, "go.mod"), io.Discard))

		// WHEN
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard}))

		// THEN
		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)
		ver, found := data.Requires(integrations.DatadogTracerV1)
		assert.True(t, found)
		assert.GreaterOrEqual(t, semver.Compare(ver, "v1.74.0"), 0)

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)
		assert.Contains(t, string(content), integrations.DatadogTracerV2All)
		assert.NotContains(t, string(content), integrations.DatadogTracerV1)
	})

	t.Run("another-version", func(t *testing.T) {
		tmp := scaffold(t, map[string]string{"github.com/DataDog/orchestrion": "v0.9.3"})
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard}))

		assert.FileExists(t, filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		assert.FileExists(t, filepath.Join(tmp, "go.sum"))

		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)

		rawTag, _ := version.TagInfo()
		assert.Contains(t, data.Require, gomod.Require{Path: "github.com/DataDog/orchestrion", Version: rawTag})
	})

	t.Run("no-generate", func(t *testing.T) {
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true}))

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)

		assert.NotContains(t, string(content), "//go:generate")
	})

	// These two tests exercise `go mod tidy` removing an unused require, not
	// pruneImports: the extra modules are only added to go.mod's requires, and
	// are never imported from orchestrion.tool.go, so pruneImports never even
	// considers them. Real prune coverage lives in
	// "does not falsely prune an import whose transitive replace is
	// checkout-relative" below and in internal/injector/config.

	t.Run("tidy:removes-unused-require", func(t *testing.T) {
		tmp := scaffold(t, map[string]string{"github.com/digitalocean/sample-golang": "v0.0.0-20240904143939-1e058723dcf4"})
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true}))

		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)

		assert.NotContains(t, data.Require, gomod.Require{Path: "github.com/digitalocean/sample-golang", Version: "v0.0.0-20240904143939-1e058723dcf4"})
	})

	t.Run("tidy:removes-multiple-unused-requires", func(t *testing.T) {
		tmp := scaffold(t, map[string]string{
			"github.com/digitalocean/sample-golang":  "v0.0.0-20240904143939-1e058723dcf4",
			"github.com/skyrocknroll/go-mod-example": "v0.0.0-20190130140558-29b3c92445e5",
		})
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true}))

		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)

		assert.NotContains(t, data.Require, gomod.Require{Path: "github.com/digitalocean/sample-golang", Version: "v0.0.0-20240904143939-1e058723dcf4"})
		assert.NotContains(t, data.Require, gomod.Require{Path: "github.com/skyrocknroll/go-mod-example", Version: "v0.0.0-20190130140558-29b3c92445e5"})
	})

	t.Run("does not falsely prune an import whose transitive replace is checkout-relative", func(t *testing.T) {
		// Regression test for issue #760: a dependency's own go.mod may carry
		// `replace` directives whose paths are only valid inside its own
		// checkout (dd-trace-go/orchestrion/all/v2 carries several such
		// directives, e.g. `=> ../../contrib/...`). Import paths found in that
		// dependency's orchestrion.tool.go file must be resolved from the
		// module that consumes it, never from the dependency's own directory --
		// otherwise those checkout-relative replace directives get applied and
		// fail to resolve, and the import gets misreported as unnecessary.
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		_, thisFile, _, _ := runtime.Caller(0)
		fixtureRoot := filepath.Join(thisFile, "..", "testdata", "relative-replace")
		depDir := filepath.Join(fixtureRoot, "dep")
		thingDir := filepath.Join(fixtureRoot, "thing")

		require.NoError(t, gomod.Run(ctx, "edit", filepath.Join(tmp, "go.mod"), io.Discard,
			"-require=example.com/dep@v1.0.0",
			"-replace=example.com/dep@v1.0.0="+depDir,
			"-require=example.com/thing@v1.0.0",
			"-replace=example.com/thing@v1.0.0="+thingDir,
		))

		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "example.com/dep"
)
`), 0o644))

		var out, errOut bytes.Buffer
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: &out, ErrWriter: &errOut, NoGenerate: true}))

		assert.NotContains(t, out.String(), "unnecessary import")
		assert.NotContains(t, errOut.String(), "note: keeping")

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)
		assert.Contains(t, string(content), `"example.com/dep"`)
	})

	t.Run("workspace-mode", func(t *testing.T) {
		// Regression test: `-mod` may only be `readonly` or `vendor` while in
		// workspace mode, so pruneImports's package resolution must not
		// unconditionally force `-mod=mod`, or this fails for any project
		// governed by a `go.work` file (e.g. etcd-style monorepos).
		tmp := scaffold(t, make(map[string]string))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "go.work"), []byte("go "+runtime.Version()[2:]+"\n\nuse .\n"), 0o644))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard}))

		assert.FileExists(t, filepath.Join(tmp, config.FilenameOrchestrionToolGo))
	})

	t.Run("workspace-mode-honors-replace", func(t *testing.T) {
		// Regression test: pruneImports's package resolution must not disable
		// workspace mode (e.g. via GOWORK=off) to work around the `-mod`
		// restriction above, or it would resolve a `go.work`-replaced module
		// from its plain `go.mod`-replaced (or published) copy instead of the
		// workspace's own version — silently pruning a real integration whose
		// configuration only exists in the workspace copy. Per `go help work`,
		// workspace replacements take precedence over `go.mod` replacements.
		tmp := t.TempDir()
		mainDir := filepath.Join(tmp, "main")
		fakeA := filepath.Join(tmp, "fakeA") // plain go.mod replace target: no config
		fakeB := filepath.Join(tmp, "fakeB") // go.work replace target: has config
		for _, dir := range []string{mainDir, fakeA, fakeB} {
			require.NoError(t, os.MkdirAll(dir, 0o755))
		}

		goVersion := runtime.Version()[2:]
		const fakeModule = "example.com/fakeintegration"

		require.NoError(t, os.WriteFile(filepath.Join(fakeA, "go.mod"), []byte("module "+fakeModule+"\n\ngo "+goVersion+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fakeA, "pkg.go"), []byte("package fakeintegration\n"), 0o644))

		require.NoError(t, os.WriteFile(filepath.Join(fakeB, "go.mod"), []byte("module "+fakeModule+"\n\ngo "+goVersion+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fakeB, "pkg.go"), []byte("package fakeintegration\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fakeB, config.FilenameOrchestrionYML), []byte(
			"meta: {name: name, description: description}\n"+
				"aspects: [{ id: ID, join-point: { package-name: fakeintegration }, advice: [add-blank-import: unsafe] }]",
		), 0o644))

		_, thisFile, _, _ := runtime.Caller(0)
		rootDir := filepath.Join(thisFile, "..", "..", "..")
		rawTag, _ := version.TagInfo()
		require.NoError(t, os.WriteFile(filepath.Join(mainDir, "go.mod"), []byte(fmt.Sprintf(`module example.com/wsmain

go %s

replace (
	github.com/DataDog/orchestrion %s => %s
	%s => ../fakeA
)

require (
	github.com/DataDog/orchestrion %[2]s
	%[4]s v0.0.0-00010101000000-000000000000
)
`, goVersion, rawTag, rootDir, fakeModule)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(mainDir, config.FilenameOrchestrionToolGo), []byte(`//go:build tools

package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "`+fakeModule+`"
)
`), 0o644))

		require.NoError(t, os.WriteFile(filepath.Join(tmp, "go.work"), []byte(fmt.Sprintf(`go %s

use ./main

replace %s => ./fakeB
`, goVersion, fakeModule)), 0o644))

		chdir(t, mainDir)

		// The prune decision is what we're testing, not the resulting file: a
		// separate, pre-existing bug means a pruned import's removal is never
		// persisted back to `orchestrion.tool.go` (it's already been written to
		// disk before pruning runs), so we must observe the prune decision via
		// the message `pruneImport` prints, not by re-reading the tool file.
		var out bytes.Buffer
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: &out, ErrWriter: io.Discard}))

		assert.NotContains(t, out.String(), fakeModule, "the workspace-replaced (configured) copy must win, so this import must not be pruned")
	})

	t.Run("vendor-inconsistent-after-integration-install", func(t *testing.T) {
		// Regression test for https://github.com/DataDog/orchestrion/issues/687:
		// `orchestrion pin` must not fail with "inconsistent vendoring" when
		// `github.com/DataDog/orchestrion` is already required in `go.mod` (e.g.
		// via a prior `go get`) but `vendor/` has not been re-synced yet, and
		// installing the dd-trace-go integration mutates `go.mod` directly.
		tmp := scaffold(t, map[string]string{"github.com/google/uuid": "v1.6.0"})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "main.go"), []byte(`package main

import (
	"fmt"

	"github.com/google/uuid"
)

func main() { fmt.Println(uuid.NewString()) }
`), 0o644))

		// `go mod vendor` writes `vendor/` relative to the process's working
		// directory (unlike `go mod edit`/`go mod tidy`, which only touch the
		// designated `-modfile`), so we must chdir before invoking it.
		chdir(t, tmp)

		modfile := filepath.Join(tmp, "go.mod")
		require.NoError(t, gomod.Run(ctx, "tidy", modfile, io.Discard))
		require.NoError(t, gomod.Run(ctx, "vendor", modfile, io.Discard))

		// Simulate `github.com/DataDog/orchestrion` already being required (e.g.
		// by a prior `go get`) without `vendor/` having been re-synced yet.
		rawTag, _ := version.TagInfo()
		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard, "-require=github.com/DataDog/orchestrion@"+rawTag))

		// WHEN
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard}))

		// THEN: `vendor/` must be left consistent with `go.mod`, or the `go
		// build -mod vendor` that normally follows `orchestrion pin` would fail
		// with the exact "inconsistent vendoring" error reported in #687.
		cmd := exec.CommandContext(ctx, "go", "list", "-mod=vendor", "./...")
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	})

	t.Run("workspace-vendor-inconsistent-after-integration-install", func(t *testing.T) {
		// Same as vendor-inconsistent-after-integration-install, in a workspace
		// vendored with `go work vendor` (https://github.com/DataDog/orchestrion/issues/572):
		// pruneImports loads packages from the workspace's vendor directory, so
		// `orchestrion pin` must re-vendor the workspace after installing the
		// dd-trace-go integration, and leave it vendored as a workspace.
		tmp := scaffold(t, map[string]string{"github.com/google/uuid": "v1.6.0"})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "main.go"), []byte(`package main

import (
	"fmt"

	"github.com/google/uuid"
)

func main() { fmt.Println(uuid.NewString()) }
`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "go.work"), []byte("go "+runtime.Version()[2:]+"\n\nuse .\n"), 0o644))
		chdir(t, tmp)
		t.Setenv("GOWORK", "auto")

		modfile := filepath.Join(tmp, "go.mod")
		require.NoError(t, gomod.Run(ctx, "tidy", modfile, io.Discard))
		cmd := exec.CommandContext(ctx, "go", "work", "vendor")
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))

		// Simulate `github.com/DataDog/orchestrion` already being required (e.g.
		// by a prior `go get`) without `vendor/` having been re-synced yet.
		rawTag, _ := version.TagInfo()
		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard, "-require=github.com/DataDog/orchestrion@"+rawTag))

		// WHEN
		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard}))

		// THEN
		modulesTxt, err := os.ReadFile(filepath.Join(tmp, "vendor", "modules.txt"))
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(modulesTxt), "## workspace\n"), "vendor/modules.txt:\n%s", modulesTxt)
		cmd = exec.CommandContext(ctx, "go", "list", "-mod=vendor", "./...")
		cmd.Dir = tmp
		out, err = cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	})

	t.Run("prune-persists-to-tool-file", func(t *testing.T) {
		// Regression test: pruneImports only mutated the in-memory AST; nothing
		// ever wrote it back to `orchestrion.tool.go`, so a manually-added import
		// to a package with no `orchestrion.yml` was silently kept on disk even
		// though `go.mod` correctly dropped the now-unused requirement.
		tmp := scaffold(t, map[string]string{"github.com/digitalocean/sample-golang": "v0.0.0-20240904143939-1e058723dcf4"})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/digitalocean/sample-golang" // integration
)
`), 0o644))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true}))

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)
		assert.NotContains(t, string(content), "github.com/digitalocean/sample-golang")

		data, err := gomod.Parse(ctx, filepath.Join(tmp, "go.mod"))
		require.NoError(t, err)
		assert.NotContains(t, data.Require, gomod.Require{Path: "github.com/digitalocean/sample-golang", Version: "v0.0.0-20240904143939-1e058723dcf4"})
	})

	t.Run("no-prune-clears-marker-comment", func(t *testing.T) {
		// Regression test: on the `-prune=false` path, `pruneImport` clears the
		// `// integration` trailing comment on flagged imports (without removing
		// them), but that mutation was never persisted either.
		tmp := scaffold(t, map[string]string{"github.com/digitalocean/sample-golang": "v0.0.0-20240904143939-1e058723dcf4"})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/digitalocean/sample-golang" // integration
)
`), 0o644))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true, NoPrune: true}))

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)

		found := false
		for _, line := range strings.Split(string(content), "\n") {
			if !strings.Contains(line, "github.com/digitalocean/sample-golang") {
				continue
			}
			found = true
			assert.NotContains(t, line, "integration", "the `// integration` marker should have been cleared, not just the in-memory copy")
		}
		assert.True(t, found, "the unnecessary import should still be present, since -prune=false only warns")
	})

	t.Run("no-prune-preserves-foreign-comment", func(t *testing.T) {
		// Regression test: `pruneImport`'s `-prune=false` path must only clear the
		// `// integration` marker it owns, not any other (e.g. user-authored)
		// trailing comment that happens to be on the same import line.
		tmp := scaffold(t, map[string]string{"github.com/digitalocean/sample-golang": "v0.0.0-20240904143939-1e058723dcf4"})
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/digitalocean/sample-golang" // pinned manually, do not remove
)
`), 0o644))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true, NoPrune: true}))

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)

		found := false
		for _, line := range strings.Split(string(content), "\n") {
			if !strings.Contains(line, "github.com/digitalocean/sample-golang") {
				continue
			}
			found = true
			assert.Contains(t, line, "pinned manually, do not remove", "a foreign trailing comment must survive -prune=false")
		}
		assert.True(t, found, "the unnecessary import should still be present, since -prune=false only warns")
	})

	t.Run("keep-preserves-foreign-comment", func(t *testing.T) {
		// Regression test: when an import resolves to a package that does carry
		// orchestrion config, `pruneImports` must not clobber a pre-existing
		// (e.g. user-authored) trailing comment on that import line by
		// overwriting it with the `// integration` marker.
		tmp := scaffold(t, make(map[string]string))
		modfile := filepath.Join(tmp, "go.mod")
		fixtureDir := writeConfigFixture(t)

		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard,
			"-require=example.com/configuredpkg@v0.0.0",
			"-replace=example.com/configuredpkg="+fixtureDir,
		))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "example.com/configuredpkg" // pinned manually, do not remove
)
`), 0o644))
		chdir(t, tmp)

		require.NoError(t, pinOrchestrion(ctx, t, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true}))

		content, err := os.ReadFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo))
		require.NoError(t, err)

		found := false
		for _, line := range strings.Split(string(content), "\n") {
			if !strings.Contains(line, "example.com/configuredpkg") {
				continue
			}
			found = true
			assert.Contains(t, line, "pinned manually, do not remove", "a foreign trailing comment must not be overwritten by the `// integration` marker")
			assert.NotContains(t, line, "// integration")
		}
		assert.True(t, found, "the import carrying orchestrion config must be kept")
	})

	t.Run("hasconfig-resolution-error-warns-and-keeps-import", func(t *testing.T) {
		// Regression test: pruneImports must not treat a [config.HasConfig] error
		// caused by a package failing to *resolve* the same as "there is no
		// config". Doing so would silently strip a working integration; the fix
		// is to warn and leave the import untouched instead.
		//
		// This calls pruneImports directly: PinOrchestrion runs `go mod tidy`
		// first, which already fails hard on an unresolvable import, so the
		// error branch is not reachable from that entry point.
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		toolDotGo := filepath.Join(tmp, config.FilenameOrchestrionToolGo)
		require.NoError(t, os.WriteFile(toolDotGo, []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/DataDog/orchestrion/this-package-does-not-exist-zzz" // integration
)
`), 0o644))

		dstFile, err := parseOrchestrionToolGo(toolDotGo)
		require.NoError(t, err)
		importSet := importSetFrom(dstFile)

		var out, errOut bytes.Buffer
		pruned, err := pruneImports(context.Background(), tmp, importSet, Options{Writer: &out, ErrWriter: &errOut})
		require.NoError(t, err)

		assert.False(t, pruned)
		assert.Contains(t, errOut.String(), "note: keeping \"github.com/DataDog/orchestrion/this-package-does-not-exist-zzz\"")
		assert.NotContains(t, out.String(), "removed \"github.com/DataDog/orchestrion/this-package-does-not-exist-zzz\"")

		decl := importSet.Find("github.com/DataDog/orchestrion/this-package-does-not-exist-zzz")
		require.NotNil(t, decl, "the import whose config status couldn't be determined must not be pruned")
		assert.Contains(t, strings.Join(decl.Decs.End, " "), "// integration", "the import must be left completely untouched when its config status can't be determined")
	})

	t.Run("hasconfig-resolution-error-warns-and-keeps-import-no-prune", func(t *testing.T) {
		// Same as above, but with -prune=false: the import must be equally
		// untouched (unlike the plain "no config" case, which clears the `//
		// integration` marker under NoPrune).
		//
		// This calls pruneImports directly: PinOrchestrion runs `go mod tidy`
		// first, which already fails hard on an unresolvable import, so the
		// error branch is not reachable from that entry point.
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		toolDotGo := filepath.Join(tmp, config.FilenameOrchestrionToolGo)
		require.NoError(t, os.WriteFile(toolDotGo, []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/DataDog/orchestrion/this-package-does-not-exist-zzz" // integration
)
`), 0o644))

		dstFile, err := parseOrchestrionToolGo(toolDotGo)
		require.NoError(t, err)
		importSet := importSetFrom(dstFile)

		var out, errOut bytes.Buffer
		pruned, err := pruneImports(context.Background(), tmp, importSet, Options{Writer: &out, ErrWriter: &errOut, NoPrune: true})
		require.NoError(t, err)

		assert.False(t, pruned)
		assert.Contains(t, errOut.String(), "note: keeping \"github.com/DataDog/orchestrion/this-package-does-not-exist-zzz\"")
		assert.NotContains(t, out.String(), "it would be removed without -prune=false")

		decl := importSet.Find("github.com/DataDog/orchestrion/this-package-does-not-exist-zzz")
		require.NotNil(t, decl, "the import whose config status couldn't be determined must not be pruned")
		assert.Contains(t, strings.Join(decl.Decs.End, " "), "// integration", "the import must be left completely untouched when its config status can't be determined, even with -prune=false")
	})

	t.Run("invalid-config-fails-pin", func(t *testing.T) {
		// Regression test: unlike a resolution failure, a genuinely malformed
		// orchestrion.tool.go in a dependency (one that was actually found and
		// opened, but fails to parse) must not be swallowed as "we don't know" --
		// `pin` must fail loudly instead of silently keeping the broken import.
		// -prune=false does not change this: the check happens before pruning is
		// even considered.
		tmp := scaffold(t, make(map[string]string))
		modfile := filepath.Join(tmp, "go.mod")
		fixtureDir := writeBrokenConfigFixture(t)

		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard,
			"-require=example.com/brokenpkg@v0.0.0",
			"-replace=example.com/brokenpkg="+fixtureDir,
		))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "example.com/brokenpkg" // integration
)
`), 0o644))
		chdir(t, tmp)

		err := PinOrchestrion(ctx, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true})
		require.ErrorContains(t, err, "example.com/brokenpkg")
		require.ErrorContains(t, err, "invalid orchestrion configuration")
	})

	t.Run("invalid-yml-fails-pin-with-validate", func(t *testing.T) {
		// Regression test: an orchestrion.yml that fails JSON-schema validation
		// must cause `pin -validate` to fail, not silently succeed while leaving
		// the broken integration pinned.
		tmp := scaffold(t, make(map[string]string))
		modfile := filepath.Join(tmp, "go.mod")
		fixtureDir := t.TempDir()

		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(
			"module example.com/invalidyml\n\ngo "+runtime.Version()[2:6]+"\n",
		), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "pkg.go"), []byte("package invalidyml\n"), 0o644))
		// Invalid: missing the required "meta" block.
		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, config.FilenameOrchestrionYML), []byte(
			"aspects: [{ id: ID, join-point: { package-name: invalidyml }, advice: [add-blank-import: unsafe] }]",
		), 0o644))

		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard,
			"-require=example.com/invalidyml@v0.0.0",
			"-replace=example.com/invalidyml="+fixtureDir,
		))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "example.com/invalidyml" // integration
)
`), 0o644))
		chdir(t, tmp)

		err := PinOrchestrion(ctx, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true, Validate: true})
		require.ErrorContains(t, err, "example.com/invalidyml")
		require.ErrorContains(t, err, "invalid orchestrion configuration")
	})

	t.Run("invalid-yml-extends-fails-pin", func(t *testing.T) {
		// Regression test: an orchestrion.yml that is syntactically and
		// schema valid but whose "extends" references a file that doesn't
		// exist is a dangling reference -- a definitively broken
		// configuration, not a transient resolution ambiguity -- and must
		// cause `pin` to fail rather than silently keep the broken import.
		// This does not require -validate: the extends target is resolved
		// unconditionally.
		tmp := scaffold(t, make(map[string]string))
		modfile := filepath.Join(tmp, "go.mod")
		fixtureDir := t.TempDir()

		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(
			"module example.com/danglingextends\n\ngo "+runtime.Version()[2:6]+"\n",
		), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "pkg.go"), []byte("package danglingextends\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, config.FilenameOrchestrionYML), []byte(
			"meta: {name: name, description: description}\nextends: [./missing.yml]",
		), 0o644))

		require.NoError(t, gomod.Run(ctx, "edit", modfile, io.Discard,
			"-require=example.com/danglingextends@v0.0.0",
			"-replace=example.com/danglingextends="+fixtureDir,
		))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "example.com/danglingextends" // integration
)
`), 0o644))
		chdir(t, tmp)

		err := PinOrchestrion(ctx, Options{Writer: io.Discard, ErrWriter: io.Discard, NoGenerate: true})
		require.ErrorContains(t, err, "example.com/danglingextends")
		require.ErrorContains(t, err, "invalid orchestrion configuration")
	})

	t.Run("empty-tool-dot-go", func(t *testing.T) {
		tmp := scaffold(t, make(map[string]string))
		chdir(t, tmp)

		toolDotGo := filepath.Join(tmp, config.FilenameOrchestrionToolGo)
		require.NoError(t, os.WriteFile(toolDotGo, nil, 0644))

		require.ErrorContains(t, PinOrchestrion(ctx, Options{Writer: io.Discard, ErrWriter: io.Discard}), "expected 'package', found 'EOF'")
	})
}

// TestPruneImportsLoadError verifies that an import that fails to load (as
// opposed to one that loads fine but lacks orchestrion configuration) is
// left untouched with a non-fatal warning on ErrWriter, using the actual
// load error as the reason -- a resolution failure is not evidence that the
// package provides no orchestrion integrations, so it must never be pruned.
//
// This is exercised by calling pruneImports directly instead of going
// through PinOrchestrion: PinOrchestrion runs `go mod tidy` before
// pruneImports ever runs, and `go mod tidy` already fails hard on an
// unresolvable import, so the pkg.Errors branch inside pruneImports is not
// reachable from that entry point in this scenario.
func TestPruneImportsLoadError(t *testing.T) {
	ctx := context.Background()

	tmp := scaffold(t, make(map[string]string))
	chdir(t, tmp)

	toolDotGo := filepath.Join(tmp, config.FilenameOrchestrionToolGo)
	require.NoError(t, os.WriteFile(toolDotGo, []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/DataDog/orchestrion/this-package-does-not-exist-zzz"
)
`), 0o644))

	dstFile, err := parseOrchestrionToolGo(toolDotGo)
	require.NoError(t, err)
	importSet := importSetFrom(dstFile)

	var out, errOut bytes.Buffer
	pruned, err := pruneImports(ctx, tmp, importSet, Options{Writer: &out, ErrWriter: &errOut})
	require.NoError(t, err)

	assert.False(t, pruned)
	assert.NotNil(t, importSet.Find("github.com/DataDog/orchestrion/this-package-does-not-exist-zzz"))
	assert.Contains(t, errOut.String(), "note: keeping")
	assert.NotContains(t, out.String(), "there is no "+config.FilenameOrchestrionYML)
}

// TestPruneImportsBuildTagExcluded verifies that an import whose only Go file
// is excluded by build tags (so packages.Load reports pkg.Errors alongside
// pkg.IgnoredFiles) is not pruned when it has an adjacent orchestrion.tool.go,
// since config.HasConfig locates configuration via pkg.IgnoredFiles in that
// case. Reported by Codex during review of PR #891.
func TestPruneImportsBuildTagExcluded(t *testing.T) {
	ctx := context.Background()

	tmp := scaffold(t, make(map[string]string))
	chdir(t, tmp)

	pkgDir := filepath.Join(tmp, "buildtagpkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "only_tag.go"), []byte(`//go:build orchestrion_never_defined

package buildtagpkg
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, config.FilenameOrchestrionToolGo), []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
)
`), 0o644))

	toolDotGo := filepath.Join(tmp, config.FilenameOrchestrionToolGo)
	require.NoError(t, os.WriteFile(toolDotGo, []byte(`//go:build tools
package tools

import (
	_ "github.com/DataDog/orchestrion"
	_ "github.com/DataDog/orchestrion/pin-test/buildtagpkg"
)
`), 0o644))

	dstFile, err := parseOrchestrionToolGo(toolDotGo)
	require.NoError(t, err)
	importSet := importSetFrom(dstFile)

	var out bytes.Buffer
	pruned, err := pruneImports(ctx, tmp, importSet, Options{Writer: &out, ErrWriter: io.Discard})
	require.NoError(t, err)

	assert.False(t, pruned)
	assert.NotNil(t, importSet.Find("github.com/DataDog/orchestrion/pin-test/buildtagpkg"))
	assert.Empty(t, out.String())
}

var goModTemplate = template.Must(template.New("go-mod").Parse(`module github.com/DataDog/orchestrion/pin-test

go {{ .GoVersion }}

replace (
	github.com/DataDog/orchestrion {{ .OrchestrionVersion }} => {{ .OrchestrionPath }}
)

require (
{{- range $path, $version := .Require }}
	{{ $path }} {{ $version }}
{{- end }}
)
`))

func chdir(t *testing.T, dir string) {
	t.Helper()

	oldwd, err := os.Getwd()
	require.NoError(t, err)

	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { require.NoError(t, os.Chdir(oldwd)) })
}

// writeConfigFixture creates a standalone Go module in a fresh temp directory
// containing a valid `orchestrion.yml`, so [config.HasConfig] resolves it as
// carrying orchestrion configuration.
func writeConfigFixture(t *testing.T) string {
	t.Helper()
	fixtureDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(
		"module example.com/configuredpkg\n\ngo "+runtime.Version()[2:6]+"\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "pkg.go"), []byte("package configuredpkg\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, config.FilenameOrchestrionYML), []byte(
		"meta: {name: name, description: description}\naspects: [{ id: ID, join-point: { package-name: configuredpkg }, advice: [add-blank-import: unsafe] }]",
	), 0o644))

	return fixtureDir
}

// writeBrokenConfigFixture creates a standalone Go module in a fresh temp
// directory containing a valid `.go` file (so [config.HasConfig]'s
// `packageRoot` resolves to a non-empty directory) alongside a syntactically
// invalid `orchestrion.tool.go` file. Parsing the latter returns a hard error
// out of `go/parser`, which is distinct from `fs.ErrNotExist`, and is thus the
// deterministic way to force [config.HasConfig] to return an
// [config.ErrInvalidConfig] error: the package resolves fine, but its own
// configuration file is genuinely malformed.
func writeBrokenConfigFixture(t *testing.T) string {
	t.Helper()
	fixtureDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(
		"module example.com/brokenpkg\n\ngo "+runtime.Version()[2:6]+"\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, "pkg.go"), []byte("package brokenpkg\n"), 0o644))
	// Deliberately unterminated import block: this fails `parser.ParseFile`
	// (used by [config.Loader.loadGoFile]) rather than merely `go build`.
	require.NoError(t, os.WriteFile(filepath.Join(fixtureDir, config.FilenameOrchestrionToolGo), []byte(`//go:build tools

package tools

import (
	"unterminated
`), 0o644))

	return fixtureDir
}

// writeUnresolvableImportFixture creates a standalone Go module in a fresh
// temp directory whose `orchestrion.tool.go` imports
// `github.com/digitalocean/sample-golang`, but the fixture's own `go.mod`
// replaces it with a relative path that does not exist on disk -- mirroring
// e.g. `github.com/DataDog/dd-trace-go`'s monorepo-relative `replace`
// directives, which only resolve inside its own repository checkout.
//
// `github.com/digitalocean/sample-golang` is deliberately reused (rather than
// some brand new module) so that the *outer* test module's own `go mod tidy`
// resolves it just fine from the shared module cache (it's already a real,
// published dependency used by other tests in this file) without any network
// access -- only the fixture's own broken replace, which only takes effect
// when [config.Loader] runs `go list` rooted *inside* the fixture directory,
// ever gets hit. (`github.com/DataDog/orchestrion` itself cannot be used
// here: [Loader.loadGoPackage] special-cases that exact import path and
// always returns the built-in config without ever inspecting `pkg.Errors`,
// which would silently swallow the resolution failure this fixture exists to
// exercise.)
//
// This is the deterministic way to force [config.HasConfig] to fail for
// reasons unrelated to whether the outer package's own configuration is
// valid (as opposed to [writeBrokenConfigFixture], which simulates a
// genuinely broken config).
func scaffold(t *testing.T, requires map[string]string) string {
	t.Helper()
	tmp := t.TempDir()

	_, thisFile, _, _ := runtime.Caller(0)
	rootDir := filepath.Join(thisFile, "..", "..", "..")

	goMod, err := os.Create(filepath.Join(tmp, "go.mod"))
	require.NoError(t, err)

	defer goMod.Close()

	rawTag, _ := version.TagInfo()
	require.NoError(t, goModTemplate.Execute(goMod, struct {
		GoVersion          string
		OrchestrionVersion string
		OrchestrionPath    string
		PathSep            string
		Require            map[string]string
	}{
		GoVersion:          runtime.Version()[2:6],
		OrchestrionVersion: rawTag,
		OrchestrionPath:    rootDir,
		PathSep:            string(filepath.Separator),
		Require:            requires,
	}))

	return tmp
}
