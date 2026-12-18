// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package aspect

import (
	"context"
	"fmt"
	"go/version"
	"io"
	"maps"
	"os"
	"strings"
	"sync"

	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
)

// usesGo128ExportFormat reports whether the invoked Go compiler writes
// compiler-private ('p') export data into .a archives, requiring type checking
// to read indexed ('i') export data from `go list -export` instead.
func usesGo128ExportFormat(toolchainVersion string) bool {
	if toolchainVersion == "devel" {
		return true
	}
	lang := version.Lang(toolchainVersion)
	return lang != "" && version.Compare(lang, "go1.28") >= 0
}

type exportDataLookup struct {
	ctx     context.Context
	js      *client.Client
	dir     string
	forTest string
	imports importcfg.ImportConfig

	mu         sync.Mutex
	prefetched bool
	entries    map[string]pkgs.PackageExportData
}

func (w Weaver) exportDataForTest(isTestMain bool) string {
	if isTestMain && w.isTestMain() {
		return w.packageUnderTest()
	}
	if strings.HasSuffix(w.Variant, testMainSuffix) {
		return strings.TrimSuffix(w.Variant, testMainSuffix)
	}
	return ""
}

func (w Weaver) newExportDataLookup(
	ctx context.Context,
	js *client.Client,
	dir string,
	isTestMain bool,
	imports importcfg.ImportConfig,
) *exportDataLookup {
	return &exportDataLookup{
		ctx:     ctx,
		js:      js,
		dir:     dir,
		forTest: w.exportDataForTest(isTestMain),
		imports: imports,
		entries: make(map[string]pkgs.PackageExportData),
	}
}

func (l *exportDataLookup) canonicalPath(path string) string {
	if mapped, ok := l.imports.ImportMap[path]; ok {
		return mapped
	}
	return path
}

func (l *exportDataLookup) prefetchLocked() {
	if l.prefetched {
		return
	}
	l.prefetched = true

	patterns := make([]string, 0, len(l.imports.PackageFile))
	for pkgPath := range l.imports.PackageFile {
		if pkgPath == "" || pkgPath == "unsafe" || pkgPath == "command-line-arguments" || strings.HasSuffix(pkgPath, testMainSuffix) {
			continue
		}
		patterns = append(patterns, pkgPath)
	}
	if len(patterns) == 0 {
		return
	}

	resp, err := client.Request(l.ctx, l.js, pkgs.NewExportDataRequest(l.dir, patterns, l.forTest))
	if err != nil {
		return
	}
	maps.Copy(l.entries, resp)
}

func (l *exportDataLookup) resolve(path string) (pkgs.PackageExportData, error) {
	canon := l.canonicalPath(path)

	l.mu.Lock()
	defer l.mu.Unlock()

	l.prefetchLocked()
	if entry, ok := l.entries[canon]; ok && entry.ExportFile != "" {
		return entry, nil
	}

	resp, err := client.Request(l.ctx, l.js, pkgs.NewExportDataRequest(l.dir, []string{canon}, l.forTest))
	if err != nil {
		return pkgs.PackageExportData{}, err
	}
	maps.Copy(l.entries, resp)

	if entry, ok := l.entries[canon]; ok && entry.ExportFile != "" {
		return entry, nil
	}
	if canon != path {
		return pkgs.PackageExportData{}, fmt.Errorf("mapped from %q: no export data found for %q", path, canon)
	}
	return pkgs.PackageExportData{}, fmt.Errorf("no export data found for %q", canon)
}

func (l *exportDataLookup) Lookup(path string) (io.ReadCloser, error) {
	entry, err := l.resolve(path)
	if err != nil {
		return nil, err
	}
	return os.Open(entry.ExportFile)
}

func (l *exportDataLookup) PackageName(path string) (string, error) {
	entry, err := l.resolve(path)
	if err != nil {
		return "", err
	}
	return entry.Name, nil
}
