// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// This internal test makes the Go tool build a test variant of the victim
// package, which every archive linked into the test binary must match.
package victim

import "testing"

func TestName(t *testing.T) {
	if Name != "victim" {
		t.Fatalf("Name = %q, want %q", Name, "victim")
	}
}
