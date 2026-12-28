// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package tracer2 is a second integration contrib. It also depends on the victim
// package, so the external test package has two synthetic dependencies that both
// import the package under test.
package tracer2

import "example.com/externalconflict/victim"

// Trace is what the injected wrapper calls.
func Trace() {
	_ = victim.Name
}
