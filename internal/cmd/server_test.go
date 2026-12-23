// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/orchestrion/internal/filelock"
	"github.com/DataDog/orchestrion/internal/jobserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasURLToRunningServerFailsFastOnStaleURL(t *testing.T) {
	// Bind and immediately close a local port so dialing it fails with connection refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	urlFile := filepath.Join(t.TempDir(), "jobserver.url")
	require.NoError(t, os.WriteFile(urlFile, []byte("nats://"+addr), 0o600))

	lock := filelock.MutexAt(urlFile)
	require.NoError(t, lock.RLock(context.Background()))
	t.Cleanup(func() { _ = lock.Unlock(context.Background()) })

	start := time.Now()
	url, err := hasURLToRunningServer(lock)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Empty(t, url)
	assert.Less(t, elapsed, 5*time.Second)
}

func TestStartWithURLFileOverwritesStaleURL(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	urlFile := filepath.Join(t.TempDir(), "jobserver.url")
	// Pad the stale URL so it is longer than the new server URL.
	staleURL := "nats://" + addr + "/stale-extra-bytes-that-must-be-truncated"
	require.NoError(t, os.WriteFile(urlFile, []byte(staleURL), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	done := make(chan error, 1)
	go func() {
		done <- startWithURLFile(ctx, &jobserver.Options{
			InactivityTimeout: 100 * time.Millisecond,
		}, urlFile)
	}()

	var newURL string
	require.Eventually(t, func() bool {
		data, readErr := os.ReadFile(urlFile)
		if readErr != nil || len(data) == 0 {
			return false
		}
		candidate := string(data)
		if candidate == staleURL {
			return false
		}
		newURL = candidate
		return true
	}, 10*time.Second, 20*time.Millisecond)

	assert.NotContains(t, newURL, "stale-extra-bytes")
	assert.Less(t, len(newURL), len(staleURL))

	// Remove the URL file so the server shuts down promptly.
	_ = os.Remove(urlFile)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for startWithURLFile to exit")
	}
}
