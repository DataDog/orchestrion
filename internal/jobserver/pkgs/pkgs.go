// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package pkgs

import (
	"context"
	"sync"

	"github.com/DataDog/orchestrion/internal/injector/config"
	"github.com/DataDog/orchestrion/internal/jobserver/common"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"golang.org/x/tools/go/packages"
)

const (
	subjectPrefix = "packages."

	resolveSubject    = subjectPrefix + "resolve"
	loadSubject       = subjectPrefix + "load"
	exportDataSubject = subjectPrefix + "exportdata"
)

type resolvedPackageSet struct {
	response                 ResolveResponse
	packages                 []*packages.Package
	config                   packages.Config
	buildFlagsErr            string
	testCoverpkgInferred     bool
	testCoverageMode         string
	testPackagesWithoutTests []string
}

type service struct {
	resolved      common.Cache[resolvedPackageSet]
	loaded        common.Cache[*packages.Package]
	exportLoads   common.Cache[ExportDataResponse]
	exportMu      sync.RWMutex
	exportEntries map[string]PackageExportData
	graph         common.Graph
	serverURL     string
}

func Subscribe(ctx context.Context, serverURL string, conn *nats.Conn, stats *common.CacheStats) (config.PackageLoader, error) {
	s := &service{
		loaded:        common.NewCache[*packages.Package](stats),
		resolved:      common.NewCache[resolvedPackageSet](stats),
		exportLoads:   common.NewCache[ExportDataResponse](stats),
		exportEntries: make(map[string]PackageExportData),
		serverURL:     serverURL,
	}

	ctx = zerolog.Ctx(ctx).With().Str("nats.subject", resolveSubject).Logger().WithContext(ctx)
	_, err := conn.Subscribe(resolveSubject, common.HandleRequest(ctx, s.resolve))
	if err != nil {
		return nil, err
	}

	_, err = conn.Subscribe(loadSubject, common.HandleRequest(ctx, s.load))
	if err != nil {
		return nil, err
	}

	_, err = conn.Subscribe(exportDataSubject, common.HandleRequest(ctx, s.exportData))
	if err != nil {
		return nil, err
	}
	return s.packageLoader, nil
}
