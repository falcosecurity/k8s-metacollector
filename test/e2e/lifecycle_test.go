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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func testLifecycle(t *testing.T) {
	const (
		brokerAddr  = ":45001"
		metricsAddr = ":8085"
		probeAddr   = ":8090"
		readyURL    = "http://localhost" + probeAddr + "/readyz"
	)

	start := func(t *testing.T) (log *logBuffer, stop func()) {
		t.Helper()
		log, stop = startCollector(t, t.Output(), "--metrics-bind-address", metricsAddr,
			"--health-probe-bind-address", probeAddr, "--broker-bind-address", brokerAddr)
		waitLog(withTimeout(t, 30*time.Second), t, log, "starting grpc server")
		return log, stop
	}

	t.Run("collector gets ready and exits", func(t *testing.T) {
		_, stop := start(t)
		waitReady(withTimeout(t, 5*time.Second), t, readyURL)
		stop()
	})

	t.Run("same client subscribes and unsubscribes multiple times", func(t *testing.T) {
		log, _ := start(t)
		ctx := withTimeout(t, 10*time.Second)
		waitReady(ctx, t, readyURL)

		for range 5 {
			kill := startClient(t, "--node-name", nodeName, "--no-output=true", "--addr", brokerAddr)
			waitLog(ctx, t, log, fmt.Sprintf(`"broker.grpc-server","msg":"received watch request","node":%q`, nodeName))
			kill()
			waitLog(ctx, t, log, fmt.Sprintf(`"broker.grpc-server","msg":"stream deleted","subscriber":%q`, nodeName))
		}
	})

	t.Run("collector exits with 100 clients connected", func(t *testing.T) {
		_, stop := start(t)
		ctx := withTimeout(t, 15*time.Second)
		waitReady(ctx, t, readyURL)

		startClient(t, "--node-name", nodeName, "--no-output=true", "--num-clients=100", "--addr", brokerAddr)
		// Wait for all clients to connect.
		eventually(ctx, t, func(c *assert.CollectT) {
			_, body, err := httpGet(ctx, "http://localhost"+metricsAddr+"/metrics")
			assert.NoError(c, err)
			assert.Contains(c, body, "meta_collector_server_subscribers 100")
		})

		// Give time to informers to sync, otherwise strange errors occur.
		time.Sleep(500 * time.Millisecond)
		// Stop the collector here, while the clients are still connected: they are killed at the end of the test.
		stop()
	})
}
