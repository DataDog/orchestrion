// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package buildid

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsDevBuild(t *testing.T) {
	tests := []struct {
		name string
		bi   debug.BuildInfo
		want bool
	}{
		{
			name: "devel main version",
			bi:   debug.BuildInfo{Main: debug.Module{Version: "(devel)"}},
			want: true,
		},
		{
			name: "empty main version",
			bi:   debug.BuildInfo{Main: debug.Module{Version: ""}},
			want: true,
		},
		{
			name: "local replace on tagged main version",
			bi: debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/DataDog/orchestrion",
					Version: "v1.16.0-rc.1",
					Replace: &debug.Module{
						Path:    "/tmp/orchestrion",
						Version: "(devel)",
					},
				},
			},
			want: true,
		},
		{
			name: "fork replace on tagged main version",
			bi: debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/DataDog/orchestrion",
					Version: "v1.16.0-rc.1",
					Replace: &debug.Module{
						Path:    "github.com/example/orchestrion",
						Version: "v1.16.0-rc.1",
					},
				},
			},
			want: true,
		},
		{
			name: "clean release build",
			bi: debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/DataDog/orchestrion",
					Version: "v1.16.0",
				},
				Settings: []debug.BuildSetting{{Key: "vcs.modified", Value: "false"}},
			},
			want: false,
		},
		{
			name: "dirty release build",
			bi: debug.BuildInfo{
				Main: debug.Module{
					Path:    "github.com/DataDog/orchestrion",
					Version: "v1.16.0",
				},
				Settings: []debug.BuildSetting{{Key: "vcs.modified", Value: "true"}},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isDevBuild(&tc.bi))
		})
	}
}
