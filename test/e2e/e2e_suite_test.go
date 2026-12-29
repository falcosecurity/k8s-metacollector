// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Falco Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falcosecurity/k8s-metacollector/test/e2e"
)

const (
	mainNamespace = "nginx-test"
	// collectorLogFile keeps the output of the main collector.
	collectorLogFile = "collector.log"
)

var (
	k8sMetaCollectorBin string
	clientBin           string
	nodeName            string
	deployer            e2e.Deployer
)

// TestE2E runs all the e2e tests against one collector and one set of resources. The tests share the node and check
// that no unexpected events are received, so they must not run in parallel.
func TestE2E(t *testing.T) {
	ctx := withTimeout(t, 3*time.Minute)

	// First check that configuration variables are set.
	var ok bool
	nodeName, ok = os.LookupEnv(e2e.NodeNameEnv)
	require.True(t, ok, "%s is not set", e2e.NodeNameEnv)

	k8sMetaCollectorBin = build(ctx, t, "../../main.go", "collector")
	clientBin = build(ctx, t, "../client/main.go", "client")

	// Start the collector.
	logFile, err := os.Create(collectorLogFile)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })
	startCollector(t, logFile)
	waitReady(ctx, t, "http://localhost:8081/readyz")

	// Create the deployer
	deployer = e2e.NewDeployer("./resources/")
	// A wrong node name makes every node-filtered list empty, and the tests would pass without checking anything.
	exists, err := deployer.NodeExists(ctx, t, t.Output(), nodeName)
	require.NoError(t, err)
	require.True(t, exists, "node %q set in %s does not exist", nodeName, e2e.NodeNameEnv)

	t.Cleanup(func() {
		assert.NoError(t, deployer.CleanUp(cleanupContext(t), t, t.Output()))
	})
	// Deploy all resources. They create 8 pods: 1 pod, 2 for the deployment, 1 for the replicaset,
	// 3 for the replication controller and 1 for the daemonset on the single node.
	require.NoError(t, deployer.DeployAll(ctx, t, t.Output(), mainNamespace, 8))

	t.Run("Lifecycle", testLifecycle)
	t.Run("OnSubscribe", testOnSubscribe)
	t.Run("LiveChanges", testLiveChanges)
}

// withTimeout returns the context of the test, limited to the given timeout.
func withTimeout(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	return ctx
}

// cleanupContext returns a context for the cleanup functions, which run after the context of the test is canceled.
func cleanupContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// eventually retries the condition until it succeeds, and fails the test when the context expires. The condition runs
// in its own goroutine: it must report failures through its argument, never through t.
func eventually(ctx context.Context, t *testing.T, condition func(c *assert.CollectT)) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	require.True(t, ok, "the context has no deadline")
	require.EventuallyWithT(t, condition, time.Until(deadline), 100*time.Millisecond)
}

// consistently runs the check every second for the given duration. The check fails the test through t.
func consistently(duration time.Duration, check func()) {
	for end := time.Now().Add(duration); ; time.Sleep(time.Second) {
		check()
		if !time.Now().Before(end) {
			return
		}
	}
}

// httpGet returns the status code and the body of the response.
func httpGet(ctx context.Context, url string) (status int, body string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), err
}

// waitReady waits until the readiness probe succeeds three times in a row.
func waitReady(ctx context.Context, t *testing.T, url string) {
	t.Helper()
	passed := 0
	eventually(ctx, t, func(c *assert.CollectT) {
		status, _, err := httpGet(ctx, url)
		if err != nil || status != http.StatusOK {
			passed = 0
		} else {
			passed++
		}
		assert.GreaterOrEqual(c, passed, 3, "%s not ready: status %d, error %v", url, status, err)
	})
}

// build compiles the given main file, and returns the path of the binary.
func build(ctx context.Context, t *testing.T, mainFile, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, mainFile).CombinedOutput()
	require.NoError(t, err, "building %s: %s", mainFile, out)
	return bin
}

// logBuffer collects the output of a process.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// consume looks for the text, and drops the output up to its end: each call matches only output following the
// previous match.
func (b *logBuffer) consume(text string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := bytes.Index(b.buf.Bytes(), []byte(text))
	if i < 0 {
		return false
	}
	b.buf.Next(i + len(text))
	return true
}

// waitLog waits for the text in the output following the previous match.
func waitLog(ctx context.Context, t *testing.T, log *logBuffer, text string) {
	t.Helper()
	eventually(ctx, t, func(c *assert.CollectT) {
		assert.True(c, log.consume(text), "%q not found in the collector output", text)
	})
}

// startCollector runs the collector, and copies its output to out. The returned function terminates the collector and
// checks that it exits cleanly. It is called at the end of the test, if not called before.
func startCollector(t *testing.T, out io.Writer, args ...string) (log *logBuffer, stop func()) {
	t.Helper()
	// Not the context of the test: it is canceled before the cleanup functions run.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	cmd := exec.CommandContext(ctx, k8sMetaCollectorBin, append([]string{"run"}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Kill the collector if it does not exit in time.
	cmd.WaitDelay = 30 * time.Second

	log = &logBuffer{}
	cmd.Stdout = io.MultiWriter(out, log)
	cmd.Stderr = cmd.Stdout

	stop = sync.OnceFunc(func() {
		cancel()
		// Wait returns the context error even on a clean exit, so check the exit code.
		err := cmd.Wait()
		assert.Equal(t, 0, cmd.ProcessState.ExitCode(), "the collector did not exit cleanly: %v", err)
	})
	if err := cmd.Start(); err != nil {
		cancel()
		require.NoError(t, err)
	}
	t.Cleanup(stop)
	return log, stop
}

// startClient runs the test client. The returned function kills it. It is called at the end of the test, if not called
// before.
func startClient(t *testing.T, args ...string) (kill func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, clientBin, args...)
	cmd.Stdout = t.Output()
	cmd.Stderr = cmd.Stdout

	kill = sync.OnceFunc(func() {
		cancel()
		_ = cmd.Wait()
	})
	if err := cmd.Start(); err != nil {
		cancel()
		require.NoError(t, err)
	}
	t.Cleanup(kill)
	return kill
}
