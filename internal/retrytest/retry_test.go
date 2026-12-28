// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package retrytest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const transientDiagnostic = "go: sum.golang.org: net/http: TLS handshake timeout"

func TestDo(t *testing.T) {
	errPermanent := errors.New("exit status 1")

	t.Run("retries a transient failure then succeeds", func(t *testing.T) {
		var logs []string
		logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		attempts := 0
		err := Do(logf, "go mod tidy", func() (string, error) {
			attempts++
			if attempts == 1 {
				return transientDiagnostic, errPermanent
			}
			return "", nil
		})
		require.NoError(t, err)
		assert.Equal(t, 2, attempts)
		require.Len(t, logs, 1)
		assert.Contains(t, logs[0], "go mod tidy attempt 1 failed with a transient network error, retrying")
	})

	t.Run("fails immediately on a permanent error", func(t *testing.T) {
		attempts := 0
		err := Do(func(string, ...any) {}, "go mod tidy", func() (string, error) {
			attempts++
			return "input.go:1:1: syntax error: unexpected EOF, expected }", errPermanent
		})
		require.ErrorIs(t, err, errPermanent)
		assert.Equal(t, 1, attempts)
	})

	t.Run("exhausts the attempts on repeated transient failures", func(t *testing.T) {
		var logs []string
		logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		attempts := 0
		err := Do(logf, "go mod tidy", func() (string, error) {
			attempts++
			return transientDiagnostic, errPermanent
		})
		require.ErrorIs(t, err, errPermanent)
		assert.Equal(t, Attempts, attempts)
		// The final attempt logs no retry, since none follows it.
		require.Len(t, logs, Attempts-1)
		assert.NotContains(t, logs[Attempts-2], "attempt 3")
	})

	t.Run("does not retry when the diagnostic does not match", func(t *testing.T) {
		attempts := 0
		err := Do(func(string, ...any) {}, "go mod tidy", func() (string, error) {
			attempts++
			return "", errPermanent
		})
		require.ErrorIs(t, err, errPermanent)
		assert.Equal(t, 1, attempts)
	})
}

func TestTransientModuleError(t *testing.T) {
	for _, tc := range []struct {
		text  string
		match bool
	}{
		{text: "go: sum.golang.org: net/http: TLS handshake timeout", match: true},
		{text: "go: github.com/DataDog/orchestrion: read tcp 10.0.0.1:52124: i/o timeout", match: true},
		{text: "Get \"https://proxy.golang.org/x/@v/list\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)", match: true},
		{text: "go: github.com/x@v0.1.0: Get \"https://proxy.golang.org/x/@v/list\": connection reset by peer", match: true},
		{text: "go: github.com/x@v0.1.0: lookup proxy.golang.org: temporary failure in name resolution", match: true},
		{text: "go: github.com/x@v0.1.0: read tcp: connection refused", match: true},
		{text: "go: github.com/x@v0.1.0: unexpected EOF", match: true},
		{text: "go: errors.golang.org: 502 Bad Gateway", match: true},
		{text: "go: errors.golang.org: 503 Service Unavailable", match: true},
		{text: "input.go:1:1: syntax error: unexpected EOF, expected }", match: false},
		{text: "expected 'package', found 'EOF'", match: false},
		{text: "running `go mod tidy`: exit status 1", match: false},
		{text: "", match: false},
	} {
		assert.Equal(t, tc.match, TransientModuleError(tc.text), "text: %s", tc.text)
	}
	assert.False(t, TransientModuleError(strings.ToUpper(transientDiagnostic)), "matching is case-sensitive")
}
