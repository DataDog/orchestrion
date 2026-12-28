// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package retrytest is a test helper for retrying Go module fetch commands
// that fail with a transient network error. Fixture modules have no go.sum of
// their own, so the go command asks sum.golang.org and the module proxy for
// checksums and archives. This makes tests sensitive to temporary network
// problems, which retrying can paper over.
package retrytest

import "strings"

// Attempts is the total number of times a retried operation runs, counting the
// first attempt.
const Attempts = 3

// Do runs fn up to [Attempts] times and returns the last error. It retries
// when the diagnostic returned by fn matches [TransientModuleError]. It logs
// each retry through logf, and never logs after the final attempt, since no
// retry follows it.
//
// fn returns the diagnostic text to classify, typically the captured stderr of
// a subprocess, plus its error. Do treats the call as failed when err is
// non-nil. Callers that only have an error can pass err.Error() as the
// diagnostic.
func Do(logf func(format string, args ...any), label string, fn func() (diagnostic string, err error)) error {
	var err error
	for attempt := 1; attempt <= Attempts; attempt++ {
		var diagnostic string
		diagnostic, err = fn()
		if err == nil || !TransientModuleError(diagnostic) {
			return err
		}
		if attempt < Attempts {
			logf("%s attempt %d failed with a transient network error, retrying", label, attempt)
		}
	}
	return err
}

// TransientModuleError reports whether the go command output describes a
// temporary failure while downloading a module or verifying its checksum.
// A compiler `syntax error: unexpected EOF` diagnostic is a permanent error,
// not a network one, so it never matches.
func TransientModuleError(text string) bool {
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
		if s == "unexpected EOF" && strings.Contains(text, "syntax error") {
			continue
		}
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}
