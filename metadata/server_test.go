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

package metadata

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/falcosecurity/k8s-metacollector/pkg/subscriber"
)

const timeout = 5 * time.Second

// startServer starts a Server over an in-memory connection and returns a client connected to it.
func startServer(t *testing.T, collectors map[string]subscriber.SubsChan, opts ...func(*Server)) (MetadataClient, *sync.Map) {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	subs := &sync.Map{}

	srv := grpc.NewServer()
	metadataServer := New(logr.Discard(), subs, collectors, make(chan struct{}))
	for _, opt := range opts {
		opt(metadataServer)
	}
	RegisterMetadataServer(srv, metadataServer)
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return NewMetadataClient(conn), subs
}

func receiveMsg(t *testing.T, ch subscriber.SubsChan) subscriber.Message {
	t.Helper()

	select {
	case msg := <-ch:
		return msg
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for subscriber message")
		return subscriber.Message{}
	}
}

func loadConnection(t *testing.T, subs *sync.Map, uid string) *Connection {
	t.Helper()

	c, ok := subs.Load(uid)
	require.True(t, ok, "connection for subscriber %q not found", uid)
	conn, ok := c.(*Connection)
	require.True(t, ok)
	return conn
}

func TestWatchSubscribesAndUnsubscribes(t *testing.T) {
	t.Parallel()

	podChan := make(subscriber.SubsChan, 1)
	svcChan := make(subscriber.SubsChan, 1)
	client, subs := startServer(t, map[string]subscriber.SubsChan{
		"Pod":     podChan,
		"Service": svcChan,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Deployment has no collector and must be ignored.
	_, err := client.Watch(ctx, &Selector{
		NodeName:      "node-1",
		ResourceKinds: map[string]string{"Pod": "", "Deployment": ""},
	})
	require.NoError(t, err)

	msg := receiveMsg(t, podChan)
	require.Equal(t, "node-1", msg.NodeName)
	require.Equal(t, subscriber.Subscribed, msg.Reason)
	require.NotEmpty(t, msg.UID)

	conn := loadConnection(t, subs, msg.UID)
	require.Equal(t, "node-1", conn.Selector.NodeName)

	// Only collectors for the requested kinds are notified.
	require.Empty(t, svcChan)

	// Closing the stream from the client unsubscribes it from the collectors.
	cancel()
	msg2 := receiveMsg(t, podChan)
	require.Equal(t, subscriber.Unsubscribed, msg2.Reason)
	require.Equal(t, msg.UID, msg2.UID)

	require.Eventually(t, func() bool {
		_, ok := subs.Load(msg.UID)
		return !ok
	}, timeout, 10*time.Millisecond)
}

func TestWatchStreamsEventsSentOnConnection(t *testing.T) {
	t.Parallel()

	podChan := make(subscriber.SubsChan, 2)
	client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": podChan})

	stream, err := client.Watch(t.Context(), &Selector{
		NodeName:      "node-1",
		ResourceKinds: map[string]string{"Pod": ""},
	})
	require.NoError(t, err)

	msg := receiveMsg(t, podChan)
	conn := loadConnection(t, subs, msg.UID)

	conn.Enqueue(&Event{Reason: "Create", Uid: "uid-1", Kind: "Pod"}, func() {})

	evt, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "Create", evt.GetReason())
	require.Equal(t, "uid-1", evt.GetUid())
	require.Equal(t, "Pod", evt.GetKind())
}

func TestConnectionCloseTerminatesWatch(t *testing.T) {
	t.Parallel()

	podChan := make(subscriber.SubsChan, 2)
	client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": podChan})

	stream, err := client.Watch(t.Context(), &Selector{
		NodeName:      "node-1",
		ResourceKinds: map[string]string{"Pod": ""},
	})
	require.NoError(t, err)

	msg := receiveMsg(t, podChan)
	conn := loadConnection(t, subs, msg.UID)

	// Close must be safe to call more than once.
	conn.Close(errors.New("send failed"))
	conn.Close(errors.New("send failed again"))

	_, err = stream.Recv()
	require.ErrorContains(t, err, "send failed")

	msg2 := receiveMsg(t, podChan)
	require.Equal(t, subscriber.Unsubscribed, msg2.Reason)
	require.Equal(t, msg.UID, msg2.UID)
}

// recvUntilError reads the stream until it fails. It checks that no event is missing among the received ones, whose
// UIDs must count up from 0, and returns the error.
func recvUntilError(t *testing.T, stream Metadata_WatchClient) error {
	t.Helper()

	res := make(chan error, 1)
	var uids []string
	go func() {
		for {
			evt, err := stream.Recv()
			if err != nil {
				res <- err
				return
			}
			uids = append(uids, evt.GetUid())
		}
	}()

	select {
	case err := <-res:
		for i, uid := range uids {
			require.Equal(t, strconv.Itoa(i), uid, "events are missing from the stream")
		}
		return err
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for the stream to end")
		return nil
	}
}

func TestStalledSubscriberIsDisconnected(t *testing.T) {
	// Not parallel: it checks a global counter.
	podChan := make(subscriber.SubsChan, 2)
	client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": podChan}, func(s *Server) {
		s.sendTimeout = 100 * time.Millisecond
	})
	before := testutil.ToFloat64(slowSubscriberDisconnects)

	stream, err := client.Watch(t.Context(), &Selector{NodeName: "node-1", ResourceKinds: map[string]string{"Pod": ""}})
	require.NoError(t, err)
	msg := receiveMsg(t, podChan)
	conn := loadConnection(t, subs, msg.UID)

	// More than what the flow control window can hold, but well within the limit of pending events.
	meta := strings.Repeat("x", 1024)
	for i := range 500 {
		conn.Enqueue(&Event{Uid: strconv.Itoa(i), Meta: &meta}, func() {})
	}

	msg2 := receiveMsg(t, podChan)
	require.Equal(t, subscriber.Unsubscribed, msg2.Reason)
	require.Equal(t, msg.UID, msg2.UID)
	require.Equal(t, codes.ResourceExhausted, status.Code(recvUntilError(t, stream)))
	require.InDelta(t, before+1, testutil.ToFloat64(slowSubscriberDisconnects), 0)
}

func TestIdleSubscriberStaysConnected(t *testing.T) {
	t.Parallel()

	podChan := make(subscriber.SubsChan, 2)
	client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": podChan}, func(s *Server) {
		s.sendTimeout = time.Second
	})
	stream, err := client.Watch(t.Context(), &Selector{NodeName: "node-1", ResourceKinds: map[string]string{"Pod": ""}})
	require.NoError(t, err)
	conn := loadConnection(t, subs, receiveMsg(t, podChan).UID)

	// The send timeout must not run before the first event, nor between the events.
	for range 2 {
		time.Sleep(1200 * time.Millisecond)
		conn.Enqueue(&Event{Uid: "uid-1"}, func() {})
		_, err = stream.Recv()
		require.NoError(t, err)
	}
	require.Empty(t, podChan)
}

// While the collectors are still being notified of the subscriber, the ones already notified send it events. The
// subscriber must receive them, and if it falls behind it must be disconnected without waiting for the other
// collectors, and without receiving events that follow the lost ones.
func TestWatchWhileNotifyingCollectors(t *testing.T) {
	watchBusy := func(t *testing.T) (Metadata_WatchClient, *Connection) {
		t.Helper()
		// Nobody reads from the channel, as when the collector is busy with other subscribers.
		client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": make(subscriber.SubsChan)})
		stream, err := client.Watch(t.Context(), &Selector{NodeName: "node-1", ResourceKinds: map[string]string{"Pod": ""}})
		require.NoError(t, err)

		var conn *Connection
		require.Eventually(t, func() bool {
			subs.Range(func(_, c any) bool {
				conn, _ = c.(*Connection)
				return false
			})
			return conn != nil
		}, timeout, time.Millisecond)
		return stream, conn
	}

	t.Run("events are delivered", func(t *testing.T) {
		t.Parallel()
		stream, conn := watchBusy(t)
		conn.Enqueue(&Event{Uid: "0"}, func() {})
		evt, err := stream.Recv()
		require.NoError(t, err)
		require.Equal(t, "0", evt.GetUid())
	})

	t.Run("too many pending events", func(t *testing.T) {
		t.Parallel()
		stream, conn := watchBusy(t)
		meta := strings.Repeat("x", 1024)
		for i := range maxPendingEvents + 1000 {
			conn.Enqueue(&Event{Uid: strconv.Itoa(i), Meta: &meta}, func() {})
		}
		require.Equal(t, codes.ResourceExhausted, status.Code(recvUntilError(t, stream)))
	})
}

// Only the collectors that know about the subscriber are told that it left.
func TestCanceledWhileNotifyingCollectors(t *testing.T) {
	t.Parallel()

	busyChan := make(subscriber.SubsChan)
	client, subs := startServer(t, map[string]subscriber.SubsChan{"Pod": busyChan})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := client.Watch(ctx, &Selector{NodeName: "node-1", ResourceKinds: map[string]string{"Pod": ""}})
	require.NoError(t, err)

	connections := func() (n int) {
		subs.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	require.Eventually(t, func() bool { return connections() == 1 }, timeout, time.Millisecond)
	cancel()
	require.Eventually(t, func() bool { return connections() == 0 }, timeout, time.Millisecond)
	select {
	case msg := <-busyChan:
		require.Fail(t, "unexpected message", "%+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

// fakeStream is a stream that calls send for each event.
type fakeStream struct {
	Metadata_WatchServer
	ctx  func() context.Context
	send func(*Event) error
}

func (s fakeStream) Context() context.Context { return s.ctx() }
func (s fakeStream) Send(evt *Event) error    { return s.send(evt) }

// A subscriber that falls behind must get the last state of each resource, not each of the intermediate ones: it would
// get them all at once when it recovers, and Falco drops the events that do not fit in its queue.
func TestPendingUpdatesAreMerged(t *testing.T) {
	t.Parallel()

	conn := newConnection(&Selector{})
	var counted []string
	enqueue := func(reason, kind, uid, meta string) {
		conn.Enqueue(&Event{Reason: reason, Kind: kind, Uid: uid, Meta: &meta}, func() { counted = append(counted, meta) })
	}
	drain := func() (got []string) {
		for p, ok := conn.next(); ok; p, ok = conn.next() {
			got = append(got, strings.Join([]string{p.evt.GetReason(), p.evt.GetKind(), p.evt.GetUid(), p.evt.GetMeta()}, " "))
			p.sent()
		}
		return got
	}

	enqueue("Create", "Pod", "a", "1")
	enqueue("Update", "Pod", "a", "2")
	enqueue("Update", "Pod", "b", "3")
	enqueue("Update", "Service", "a", "4") // Another kind, not the same resource.
	enqueue("Update", "Pod", "a", "5")     // Replaces 2.
	enqueue("Delete", "Pod", "a", "6")
	enqueue("Update", "Pod", "b", "7") // Replaces 3.
	enqueue("Create", "Pod", "a", "8")
	enqueue("Update", "Pod", "a", "9") // Must not go before the delete and the create.
	require.Equal(t, []string{
		"Create Pod a 1", "Update Pod a 5", "Update Pod b 7", "Update Service a 4",
		"Delete Pod a 6", "Create Pod a 8", "Update Pod a 9",
	}, drain())
	// Only what is sent is counted.
	require.Equal(t, []string{"1", "5", "7", "4", "6", "8", "9"}, counted)

	// An update already taken by the sender must not be replaced.
	enqueue("Update", "Pod", "a", "10")
	p, ok := conn.next()
	require.True(t, ok)
	enqueue("Update", "Pod", "a", "11")
	require.Equal(t, "10", p.evt.GetMeta())
	require.Equal(t, []string{"Update Pod a 11"}, drain())

	// Sending the creation must not prevent merging the updates that follow it.
	enqueue("Create", "Pod", "c", "12")
	enqueue("Update", "Pod", "c", "13")
	_, ok = conn.next()
	require.True(t, ok)
	enqueue("Update", "Pod", "c", "14")
	require.Equal(t, []string{"Update Pod c 14"}, drain())

	// No matter how many times the resources change, the subscriber is not too slow.
	for i := range 2 * maxPendingEvents {
		enqueue("Update", "Pod", strconv.Itoa(i%10), "x")
	}
	require.False(t, conn.closed())
	require.Len(t, drain(), 10)
	require.Empty(t, conn.updates)

	// An update can replace another one even when there is no room for more events.
	for i := range maxPendingEvents {
		enqueue("Update", "Pod", strconv.Itoa(i), "x")
	}
	enqueue("Update", "Pod", "0", "y")
	require.False(t, conn.closed())
	enqueue("Update", "Pod", "one too many", "x")
	require.True(t, conn.closed())
}

// The memory used by the pending events is limited, not only their number.
func TestPendingBytesAreLimited(t *testing.T) {
	t.Parallel()

	const third = maxPendingBytes / 3
	newEvent := func(reason, uid string, size int) *Event {
		meta := strings.Repeat("x", size)
		return &Event{Reason: reason, Uid: uid, Meta: &meta}
	}
	enqueue := func(conn *Connection, reason, uid string, size int) {
		conn.Enqueue(newEvent(reason, uid, size), func() {})
	}

	t.Run("too many bytes", func(t *testing.T) {
		t.Parallel()
		conn := newConnection(&Selector{})
		enqueue(conn, "Create", "a", third)
		enqueue(conn, "Create", "b", third)
		require.False(t, conn.closed())
		enqueue(conn, "Create", "c", third+1)
		require.True(t, conn.closed())
		require.ErrorIs(t, conn.err, errSlowSubscriber)
		require.Len(t, conn.pending, 2)
	})

	t.Run("sent events do not count", func(t *testing.T) {
		t.Parallel()
		conn := newConnection(&Selector{})
		for range 10 {
			enqueue(conn, "Create", "a", third)
			enqueue(conn, "Update", "a", third)
			for range 2 {
				_, ok := conn.next()
				require.True(t, ok)
			}
		}
		require.False(t, conn.closed())
		require.Zero(t, conn.pendingBytes)
	})

	t.Run("replaced updates do not count", func(t *testing.T) {
		t.Parallel()
		conn := newConnection(&Selector{})
		enqueue(conn, "Create", "a", third)
		for range 10 {
			enqueue(conn, "Update", "a", third)
		}
		require.False(t, conn.closed())
		// The new one is bigger.
		enqueue(conn, "Update", "a", 2*third+1)
		require.True(t, conn.closed())
	})

	t.Run("a single event is always accepted", func(t *testing.T) {
		t.Parallel()
		conn := newConnection(&Selector{})
		// Otherwise the subscriber could never complete the initial sync.
		enqueue(conn, "Update", "a", maxPendingBytes+1)
		enqueue(conn, "Update", "a", maxPendingBytes+2)
		require.False(t, conn.closed())
		enqueue(conn, "Create", "b", 1)
		require.True(t, conn.closed())
	})
}

// Once an event is lost the subscriber must not get the following ones, even if there is room for them again.
func TestNoEventsAfterLostOne(t *testing.T) {
	t.Parallel()

	conn := newConnection(&Selector{})
	sending, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var sent []string
	stream := fakeStream{ctx: t.Context, send: func(evt *Event) error {
		if len(sent) == 0 {
			close(sending)
			<-release
		}
		sent = append(sent, evt.GetUid())
		return nil
	}}
	go func() {
		conn.send(stream, time.Minute)
		close(exited)
	}()

	conn.Enqueue(&Event{Uid: "first"}, func() {})
	<-sending
	for range maxPendingEvents {
		conn.Enqueue(&Event{Uid: "pending"}, func() {})
	}
	require.False(t, conn.closed())
	conn.Enqueue(&Event{Uid: "lost"}, func() {})
	require.True(t, conn.closed())

	// Make room for another event, as the sender does.
	_, ok := conn.next()
	require.True(t, ok)
	conn.Enqueue(&Event{Uid: "after the lost one"}, func() {})
	require.Len(t, conn.pending, maxPendingEvents-1)

	close(release)
	<-exited
	require.Equal(t, []string{"first"}, sent)
}

func TestConnectionSendReturns(t *testing.T) {
	t.Parallel()

	run := func(stream Metadata_WatchServer) (conn *Connection, exited chan struct{}) {
		conn = newConnection(&Selector{})
		exited = make(chan struct{})
		go func() {
			conn.send(stream, timeout)
			close(exited)
		}()
		return conn, exited
	}
	wait := func(t *testing.T, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(timeout):
			require.FailNow(t, "timed out")
		}
	}

	t.Run("when the connection is closed", func(t *testing.T) {
		t.Parallel()
		conn, exited := run(fakeStream{})
		conn.Close(nil)
		wait(t, exited)
	})

	t.Run("when sending fails", func(t *testing.T) {
		t.Parallel()
		sendErr := errors.New("send failed")
		conn, exited := run(fakeStream{ctx: t.Context, send: func(*Event) error { return sendErr }})
		conn.Enqueue(&Event{}, func() { t.Error("a failed send must not be reported as sent") })
		wait(t, conn.done)
		require.ErrorIs(t, conn.err, sendErr)
		wait(t, exited)
	})

	t.Run("without error when the client leaves while sending", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		conn, exited := run(fakeStream{ctx: func() context.Context { return ctx }, send: func(*Event) error {
			cancel()
			return ctx.Err()
		}})
		conn.Enqueue(&Event{}, func() { t.Error("a failed send must not be reported as sent") })
		wait(t, exited)
		require.NoError(t, conn.err)
	})
}
