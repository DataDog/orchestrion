// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package aspect

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUsesGo128ExportFormat(t *testing.T) {
	assert.False(t, usesGo128ExportFormat(""))
	assert.False(t, usesGo128ExportFormat("go1.26.11"))
	assert.False(t, usesGo128ExportFormat("go1.27.5"))
	assert.True(t, usesGo128ExportFormat("go1.28rc1"))
	assert.True(t, usesGo128ExportFormat("go1.28.0"))
	assert.True(t, usesGo128ExportFormat("go1.29"))
	assert.True(t, usesGo128ExportFormat("devel"))
}
