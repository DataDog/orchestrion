// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package hygiene

// The declarations below are package-scope names that occupy alias candidates
// for the imports the rewrite needs: Go rejects a file-scope import name
// that equals a package-scope identifier, and the caller values must stay
// intact through the weaving.

var (
	slices               = 1
	opts                 = 2
	__orchestrion_slices = 3
	__orchestrion_lib    = 4
	append               = 5
)
