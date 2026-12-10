// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctionCallSchemaDocumentation(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, documentSchema(dir))

	for _, tc := range []struct {
		path  string
		rules []string
	}{
		{
			path: "join-points/function-call.md",
			rules: []string{
				`title: "function-call"`,
				"type checker confirms that the operand is a generic function",
				"When that type information is unavailable, an indexed callee does not match",
				"Ordinary indexing of function values and generic type conversions do not match",
				"Parenthesized callees, indirect calls through stored function values, and explicit instantiations of methods of generic types do not match",
			},
		},
		{
			path: "advice/replace-function.md",
			rules: []string{
				`title: "replace-function"`,
				"replaces only the function operand",
				"preserves the explicit type arguments in their original order",
				"A non-generic replacement cannot accept retained type arguments",
				"Incompatible replacements produce invalid Go code that the compiler rejects",
				"including ordinary value indexes and indexed callees without type information, the advice replaces the whole callee",
				"On the operand-only path, the advice does not infer, remove, or reorder explicit type arguments",
			},
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rendered, err := os.ReadFile(filepath.Join(dir, tc.path))
			require.NoError(t, err)
			for _, rule := range tc.rules {
				assert.Contains(t, string(rendered), rule)
			}
		})
	}
}
