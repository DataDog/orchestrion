// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package injector

import "context"

// RestoreCaptureFunc exposes the restore hook to external tests.
type RestoreCaptureFunc = restoreCaptureFunc

// WithRestoreCapture returns ctx with the provided restore-capture hook attached. It is test
// instrumentation only, and attaching a nil hook leaves the context unchanged.
func WithRestoreCapture(ctx context.Context, hook RestoreCaptureFunc) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, restoreCaptureContextKey{}, hook)
}
