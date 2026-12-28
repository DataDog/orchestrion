// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/orchestrion/test/e2e"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testBudget is how long the instrumented test build is given to complete. The
// fixture is tiny and depends on no tracer integration, but `-toolexec` builds
// re-compile the standard library, so a cold build cache still needs minutes.
const testBudget = 4 * time.Minute

// TestExternalTestPackage builds and runs the tests of a package whose external
// test package calls a function an aspect instruments. The aspect injects a
// dependency on a package that depends on the package under test, which is the
// shape of every tracer integration: the contrib package imports the library it
// instruments.
//
// The package under test has internal tests too, so the Go tool builds a test
// variant of it. The synthetic dependency must then be rebuilt against that test
// variant, and so must the external test package that imports it. Without that,
// the build fails with a synthetic dependency error.
func TestExternalTestPackage(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping e2e external test package test in short mode")
	}

	orchestrionBin := e2e.FindOrchestrionBinary(t)
	t.Logf("Using orchestrion binary: %s", orchestrionBin)

	workDir := e2e.CreateWorkDir(t, "testdata/externaltest")

	logFile, err := os.Create(filepath.Join(workDir, "test.log"))
	require.NoError(t, err)
	defer logFile.Close()
	log := e2e.Logger(t, logFile)

	ctx, cancel := context.WithTimeout(context.Background(), testBudget)
	defer cancel()

	cmd := exec.CommandContext(ctx, orchestrionBin, "go", "test", "./...")
	cmd.Dir = workDir
	// The fixture provides its own `orchestrion.tool.go`, and needs no tracer
	// integration at all: skip automatic pinning so that the reproduction neither
	// reaches out to the network nor builds anything it does not need.
	cmd.Env = append(os.Environ(), "DD_ORCHESTRION_IS_GOMOD_VERSION=true")

	log("Testing %q with a budget of %v...", workDir, testBudget)
	start := time.Now()
	output, err := cmd.CombinedOutput()
	log("Test run returned after %v", time.Since(start))

	testLog := filepath.Join(workDir, "build.log")
	require.NoError(t, os.WriteFile(testLog, output, 0o600))

	require.NoError(t, ctx.Err(),
		"`orchestrion go test` made no progress within %v.\nOutput:\n%s", testBudget, output)
	require.NoError(t, err,
		"`orchestrion go test` failed on an external test package with a synthetic dependency.\nOutput:\n%s", output)
	assert.Contains(t, string(output), "ok  \texample.com/externaltest/victim",
		"the instrumented tests of the package under test must run and pass")
}
