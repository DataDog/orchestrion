// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package advice_test

import (
	"fmt"
	"slices"
	"testing"
)

var appendArgsBenchmarkSink []*int

func BenchmarkAppendArgs(b *testing.B) {
	for _, count := range []int{0, 1, 5} {
		opts := make([]*int, count)
		value := 42
		for i := range opts {
			opts[i] = &value
		}
		b.Run(fmt.Sprintf("Options%d", count), func(b *testing.B) {
			b.Run("AppendClosure", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					appendArgsBenchmarkSink = func(xs []*int) []*int {
						return append(xs, &value)
					}(append([]*int{}, opts...)) //nolint:revive // Benchmark the original generated expression.
				}
			})
			b.Run("ConcatClone", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					appendArgsBenchmarkSink = slices.Concat[[]*int](slices.Clone[[]*int](opts), []*int{&value})
				}
			})
		})
	}
}
