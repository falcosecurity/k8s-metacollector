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

package broker

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/falcosecurity/k8s-metacollector/metadata"
	"github.com/falcosecurity/k8s-metacollector/pkg/events"
	"github.com/falcosecurity/k8s-metacollector/pkg/fields"
	"github.com/falcosecurity/k8s-metacollector/pkg/subscriber"
)

const timeout = 5 * time.Second

// freeAddr returns a local address with a port that is free at the time of the call.
func freeAddr(t *testing.T) string {
	t.Helper()

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	return addr
}

func watch(t *testing.T, ctx context.Context, addr, node, kind string) metadata.Metadata_WatchClient {
	t.Helper()

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	stream, err := metadata.NewMetadataClient(conn).Watch(ctx, &metadata.Selector{
		NodeName:      node,
		ResourceKinds: map[string]string{kind: ""},
	}, grpc.WaitForReady(true))
	require.NoError(t, err)
	return stream
}

func recvEvent(t *testing.T, stream metadata.Metadata_WatchClient) *metadata.Event {
	t.Helper()

	type result struct {
		evt *metadata.Event
		err error
	}
	res := make(chan result, 1)
	go func() {
		evt, err := stream.Recv()
		res <- result{evt, err}
	}()

	select {
	case r := <-res:
		require.NoError(t, r.err)
		return r.evt
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for event")
		return nil
	}
}

// subscriberUIDs reads n subscription messages and returns the subscriber UID for each node.
func subscriberUIDs(t *testing.T, ch subscriber.SubsChan, n int) map[string]string {
	t.Helper()

	uids := make(map[string]string, n)
	for range n {
		select {
		case msg := <-ch:
			require.Equal(t, subscriber.Subscribed, msg.Reason)
			uids[msg.NodeName] = msg.UID
		case <-time.After(timeout):
			require.FailNow(t, "timed out waiting for subscription")
		}
	}
	return uids
}

func TestBrokerRoutesEventsToSubscribers(t *testing.T) {
	t.Parallel()

	// The metrics are global and keyed by resource kind, so use a kind unique to this test.
	const kind = "TestBrokerRoutesEventsKind"
	collectorChan := make(subscriber.SubsChan, 4)
	queue := NewBlockingChannel(10)
	addr := freeAddr(t)

	br, err := New(logr.Discard(), queue, map[string]subscriber.SubsChan{kind: collectorChan}, WithAddress(addr))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startErr := make(chan error, 1)
	go func() {
		startErr <- br.Start(ctx)
	}()

	clientCtx, clientCancel := context.WithCancel(ctx)
	defer clientCancel()
	stream1 := watch(t, clientCtx, addr, "node-1", kind)
	stream2 := watch(t, clientCtx, addr, "node-2", kind)
	uids := subscriberUIDs(t, collectorChan, 2)

	newEvt := func(reason, uid string, subs ...string) *events.Event {
		s := make(fields.Subscribers)
		for _, sub := range subs {
			s.Add(sub)
		}
		return &events.Event{Event: &metadata.Event{Reason: reason, Uid: uid, Kind: kind}, Subs: s}
	}

	dispatched := func(reason string) float64 {
		return testutil.ToFloat64(dispatchedEvents.WithLabelValues(kind, reason))
	}
	createBefore, updateBefore, deleteBefore := dispatched(events.Create), dispatched(events.Update), dispatched(events.Delete)

	queue.Push(context.Background(), newEvt(events.Create, "only-node-1", uids["node-1"]))
	queue.Push(context.Background(), newEvt(events.Update, "only-node-2", uids["node-2"]))
	queue.Push(context.Background(), newEvt(events.Delete, "both", uids["node-1"], uids["node-2"], "unknown-subscriber"))

	require.Equal(t, "only-node-1", recvEvent(t, stream1).GetUid())
	require.Equal(t, "both", recvEvent(t, stream1).GetUid())
	require.Equal(t, "only-node-2", recvEvent(t, stream2).GetUid())
	require.Equal(t, "both", recvEvent(t, stream2).GetUid())

	// Dispatched events are counted once per subscriber that received them.
	// They are counted right after being sent, so they may be received before being counted.
	require.Eventually(t, func() bool {
		return dispatched(events.Create) == createBefore+1 &&
			dispatched(events.Update) == updateBefore+1 &&
			dispatched(events.Delete) == deleteBefore+2
	}, timeout, 10*time.Millisecond)

	// Disconnected subscribers are unsubscribed from the collectors.
	clientCancel()
	for range 2 {
		select {
		case msg := <-collectorChan:
			require.Equal(t, subscriber.Unsubscribed, msg.Reason)
		case <-time.After(timeout):
			require.FailNow(t, "timed out waiting for unsubscription")
		}
	}

	cancel()
	select {
	case err := <-startErr:
		require.NoError(t, err)
	case <-time.After(timeout):
		require.FailNow(t, "broker did not stop")
	}
}

// startBroker starts a broker with a subscriber for each of the nodes. It returns the queue of the broker, and the
// stream and the UID of each subscriber.
func startBroker(t *testing.T, kind string, nodes ...string) (
	queue *BlockingChannel, streams map[string]metadata.Metadata_WatchClient, uids map[string]string) {
	t.Helper()

	collectorChan := make(subscriber.SubsChan, 2*len(nodes))
	queue = NewBlockingChannel(1)
	addr := freeAddr(t)
	br, err := New(logr.Discard(), queue, map[string]subscriber.SubsChan{kind: collectorChan}, WithAddress(addr))
	require.NoError(t, err)
	go func() { _ = br.Start(t.Context()) }()

	streams = make(map[string]metadata.Metadata_WatchClient, len(nodes))
	for _, node := range nodes {
		streams[node] = watch(t, t.Context(), addr, node, kind)
	}
	return queue, streams, subscriberUIDs(t, collectorChan, len(nodes))
}

// A subscriber that does not read its stream must not hold back the others.
func TestBrokerStalledSubscriberDoesNotBlockOthers(t *testing.T) {
	t.Parallel()

	const kind = "TestBrokerStalledSubscriberKind"
	const stalledEvents = 3000
	queue, streams, uids := startBroker(t, kind, "stalled", "healthy")
	dispatched := dispatchedEvents.WithLabelValues(kind, events.Create)
	before := testutil.ToFloat64(dispatched)

	// More than what the flow control window of the stream can hold.
	meta := strings.Repeat("x", 1024)
	pushCtx, pushCancel := context.WithTimeout(t.Context(), timeout)
	defer pushCancel()
	push := func(uid, sub string) {
		queue.Push(pushCtx, &events.Event{
			Event: &metadata.Event{Reason: events.Create, Uid: uid, Kind: kind, Meta: &meta},
			Subs:  fields.Subscribers{sub: {}},
		})
	}
	for range stalledEvents {
		push("stalled", uids["stalled"])
	}
	push("healthy", uids["healthy"])
	require.NoError(t, pushCtx.Err(), "the stalled subscriber blocked the queue")
	require.Equal(t, "healthy", recvEvent(t, streams["healthy"]).GetUid())

	// The events still waiting to be sent are not counted as dispatched.
	require.Less(t, testutil.ToFloat64(dispatched)-before, float64(stalledEvents/2))
}

// A subscriber that keeps reading must get all the events of a burst, in order, even when it is slower than the
// collectors: a node with many resources gets such a burst each time it subscribes.
func TestBrokerSlowSubscriberReceivesWholeBurst(t *testing.T) {
	t.Parallel()

	const kind = "TestBrokerSlowSubscriberKind"
	const burst = 10000
	queue, streams, uids := startBroker(t, kind, "slow")

	go func() {
		meta := strings.Repeat("x", 1024)
		for i := range burst {
			queue.Push(t.Context(), &events.Event{
				Event: &metadata.Event{Reason: events.Create, Uid: strconv.Itoa(i), Kind: kind, Meta: &meta},
				Subs:  fields.Subscribers{uids["slow"]: {}},
			})
		}
	}()

	// Do not read until the burst is well ahead of the subscriber.
	time.Sleep(300 * time.Millisecond)
	for i := range burst {
		require.Equal(t, strconv.Itoa(i), recvEvent(t, streams["slow"]).GetUid())
	}
}

func TestBrokerSetupErrors(t *testing.T) {
	const missingCert, missingKey = "/does/not/exist/tls.crt", "/does/not/exist/tls.key"

	tests := []struct {
		name string
		// opts are the options used to create the broker.
		opts []Option
		// busyAddress makes the broker bind to an address already in use.
		busyAddress bool
		wantNewErr  bool
	}{
		{
			name:       "missing TLS files",
			opts:       []Option{WithTLS(missingCert, missingKey)},
			wantNewErr: true,
		},
		{
			name:       "only TLS cert path set",
			opts:       []Option{WithTLS(missingCert, "")},
			wantNewErr: true,
		},
		{
			name:       "only TLS key path set",
			opts:       []Option{WithTLS("", missingKey)},
			wantNewErr: true,
		},
		{
			name:        "address already in use",
			busyAddress: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			opts := test.opts
			if test.busyAddress {
				lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer lis.Close()
				opts = append(opts, WithAddress(lis.Addr().String()))
			}

			br, err := New(logr.Discard(), NewBlockingChannel(1), nil, opts...)
			if test.wantNewErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Error(t, br.Start(t.Context()))
		})
	}
}

func TestBrokerShutdownWithConnectedSubscribers(t *testing.T) {
	t.Parallel()

	const kind = "TestBrokerShutdownKind"
	collectorChan := make(subscriber.SubsChan, 4)
	addr := freeAddr(t)

	br, err := New(logr.Discard(), NewBlockingChannel(1), map[string]subscriber.SubsChan{kind: collectorChan}, WithAddress(addr))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startErr := make(chan error, 1)
	go func() {
		startErr <- br.Start(ctx)
	}()

	// Subscribers stay connected while the broker shuts down.
	stream1 := watch(t, t.Context(), addr, "node-1", kind)
	stream2 := watch(t, t.Context(), addr, "node-2", kind)
	subscriberUIDs(t, collectorChan, 2)

	cancel()
	select {
	case err := <-startErr:
		require.NoError(t, err)
	case <-time.After(timeout):
		require.FailNow(t, "broker did not stop")
	}

	// The broker closed the streams. The collectors are shutting down too, so notifying them
	// about the closed streams is not required.
	for _, stream := range []metadata.Metadata_WatchClient{stream1, stream2} {
		_, err := stream.Recv()
		require.Error(t, err)
	}
}

func TestBrokerShutdownWhenCollectorsStopReading(t *testing.T) {
	t.Parallel()

	const kind = "TestBrokerStopReadingKind"
	// Unbuffered, as in the run command: once the collector stops reading, sends block.
	collectorChan := make(subscriber.SubsChan)
	addr := freeAddr(t)

	br, err := New(logr.Discard(), NewBlockingChannel(1), map[string]subscriber.SubsChan{kind: collectorChan}, WithAddress(addr))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startErr := make(chan error, 1)
	go func() {
		startErr <- br.Start(ctx)
	}()

	watch(t, t.Context(), addr, "node-1", kind)
	subscriberUIDs(t, collectorChan, 1)

	// The collector stops reading, as the dispatcher does on shutdown once it has no subscribers left.
	// The Watch handler must not block the broker shutdown while trying to unsubscribe.
	cancel()
	select {
	case err := <-startErr:
		require.NoError(t, err)
	case <-time.After(timeout):
		require.FailNow(t, "broker did not stop")
	}
}
