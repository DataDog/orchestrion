// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package injector

import (
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"runtime"
	"sync"

	"github.com/dave/dst/decorator"
)

type lookupResolver struct {
	lookup      importer.Lookup
	resolveName func(path string) (string, error)

	imp   types.Importer
	names map[string]string

	mu sync.Mutex
}

func (i *Injector) newRestorer(filename string) *decorator.FileRestorer {
	return &decorator.FileRestorer{
		Restorer: decorator.NewRestorerWithImports(i.ImportPath, i.restorerResolver),
		Name:     filename,
	}
}

func (r *lookupResolver) setImporter(imp types.Importer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.imp = imp
}

func (r *lookupResolver) ResolvePackage(path string) (string, error) {
	// The "unsafe" package does not have an archive, so it is hard-coded here.
	if path == "unsafe" {
		return "unsafe", nil
	}

	r.mu.Lock()
	if name, ok := r.names[path]; ok {
		r.mu.Unlock()
		return name, nil
	}
	resolveName := r.resolveName
	r.mu.Unlock()

	if resolveName != nil {
		if name, err := resolveName(path); err == nil && name != "" {
			r.mu.Lock()
			if r.names == nil {
				r.names = make(map[string]string)
			}
			r.names[path] = name
			r.mu.Unlock()
			return name, nil
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if name, ok := r.names[path]; ok {
		return name, nil
	}
	if r.names == nil {
		r.names = make(map[string]string)
	}
	if r.imp == nil {
		r.imp = importer.ForCompiler(token.NewFileSet(), runtime.Compiler, r.lookup)
	}

	pkg, err := r.imp.Import(path)
	if err != nil {
		return "", fmt.Errorf("importing package %q: %w", path, err)
	}

	r.names[path] = pkg.Name()
	return pkg.Name(), nil
}
