// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// The tests live in the external test package, as they do in most libraries that
// exercise their own public API.
package victim_test

import (
	"testing"

	"example.com/externaltest/victim"
)

func TestWork(t *testing.T) {
	if got := victim.Work(); got != "victim" {
		t.Fatalf("Work() = %q, want %q", got, "victim")
	}
	if !victim.Traced {
		t.Fatal("injected tracer.Trace did not run")
	}
}
