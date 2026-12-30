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
	"sync"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/falcosecurity/k8s-metacollector/pkg/subscriber"
)

const (
	// defaultSendTimeout is how long sending an event may block before the subscriber is disconnected. It is long because
	// a send may also block for a while when the subscriber is just slow.
	defaultSendTimeout = 60 * time.Second
	// maxPendingEvents limits the number of pending events of a subscriber. It must be out of reach for the initial sync,
	// which sends all the resources related to a node at once.
	maxPendingEvents = 16384
	// maxPendingBytes limits the total size of the pending events of a subscriber.
	maxPendingBytes = 32 << 20
	// reasonUpdate is the reason of the events for changed resources. Same as events.Update, which can not be imported.
	reasonUpdate = "Update"
)

// errSlowSubscriber closes the connections of the subscribers that do not keep up with their events. The Falco plugin
// does not reconnect after an OK status, and backs off more and more after an Unavailable one.
var errSlowSubscriber = status.Error(codes.ResourceExhausted, "subscriber too slow: it does not keep up with its events")

// pendingEvent is an event waiting to be sent.
type pendingEvent struct {
	evt *Event
	// sent is called once the event has been sent.
	sent func()
	// size is the size in bytes of the event.
	size int
}

// resourceKey identifies a resource.
type resourceKey struct {
	kind, uid string
}

// Connection used to track a subscriber connection. Each time a subscriber arrives a
// Connection is created and stored for later use by the Broker.
type Connection struct {
	Selector *Selector

	mu sync.Mutex
	// pending holds the events waiting to be sent to the subscriber.
	pending []*pendingEvent
	// pendingBytes is the total size of the pending events.
	pendingBytes int
	// updates holds the pending updates that a newer one can replace, by resource.
	updates map[resourceKey]*pendingEvent
	// ready is signaled when events are added to pending.
	ready chan struct{}

	once sync.Once
	// done is closed when the connection is closed. The err field must be read only after that.
	done chan struct{}
	err  error
}

func newConnection(selector *Selector) *Connection {
	return &Connection{
		Selector: selector,
		updates:  make(map[resourceKey]*pendingEvent),
		ready:    make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

// Enqueue queues an event to be sent to the subscriber, and calls sent once done. It never blocks: when too many events,
// or bytes, are pending the connection is closed. An update replaces the pending one of the same resource, if any, since
// events carry the whole state of the resource. Updates never move across a creation or a deletion.
func (c *Connection) Enqueue(evt *Event, sent func()) {
	// Events that follow a lost one must not be sent.
	if c.closed() {
		return
	}

	key := resourceKey{kind: evt.GetKind(), uid: evt.GetUid()}
	isUpdate := evt.GetReason() == reasonUpdate
	size := proto.Size(evt)

	c.mu.Lock()
	p, merge := c.updates[key]
	merge = merge && isUpdate
	others := c.pendingBytes
	if merge {
		others -= p.size
	}
	// An event bigger than the limit is accepted when it is the only one.
	full := (!merge && len(c.pending) >= maxPendingEvents) || (others > 0 && others+size > maxPendingBytes)
	if !full {
		if !merge {
			p = &pendingEvent{}
			c.pending = append(c.pending, p)
		}
		p.evt, p.sent, p.size = evt, sent, size
		c.pendingBytes = others + size
		if isUpdate {
			c.updates[key] = p
		} else {
			delete(c.updates, key)
		}
	}
	c.mu.Unlock()

	if full {
		c.Close(errSlowSubscriber)
		return
	}
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

// next removes the first pending event, if any.
func (c *Connection) next() (p *pendingEvent, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil, false
	}
	p = c.pending[0]
	// Do not keep the event alive through the underlying array.
	c.pending[0] = nil
	c.pending = c.pending[1:]
	c.pendingBytes -= p.size
	// From now on it can not be replaced. There may be a newer update, after a creation or a deletion.
	if key := (resourceKey{kind: p.evt.GetKind(), uid: p.evt.GetUid()}); c.updates[key] == p {
		delete(c.updates, key)
	}
	return p, true
}

// send sends the pending events until the connection is closed. It closes the connection if sending an event fails or
// takes longer than the timeout. A blocked stream.Send is released when the Watch handler returns.
func (c *Connection) send(stream Metadata_WatchServer, timeout time.Duration) {
	stalled := time.AfterFunc(timeout, func() { c.Close(errSlowSubscriber) })
	stalled.Stop()

	for {
		select {
		case <-c.ready:
		case <-c.done:
			return
		}
		// Stop as soon as the connection is closed, even if there are pending events.
		for p, ok := c.next(); ok && !c.closed(); p, ok = c.next() {
			stalled.Reset(timeout)
			err := stream.Send(p.evt)
			stalled.Stop()
			if err != nil {
				if stream.Context().Err() != nil {
					// The subscriber left while the event was being sent: it is not a failure.
					err = nil
				}
				c.Close(err)
				return
			}
			p.sent()
		}
	}
}

func (c *Connection) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Close closes the connection. Only the first call has effect.
func (c *Connection) Close(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
	})
}

// Server grpc server started by the broker that listens for new connections from subscribers.
type Server struct {
	UnimplementedMetadataServer
	// Subs are stored using as key the UID and values the connection.
	subscribers *sync.Map
	logger      logr.Logger
	collectors  map[string]subscriber.SubsChan
	// stopping is closed when the server is shutting down.
	stopping <-chan struct{}
	// sendTimeout is how long sending an event to a subscriber may block before closing its connection.
	sendTimeout time.Duration
}

// New returns a new Server. The stopping channel must be closed when the server is shutting down.
func New(logger logr.Logger, subs *sync.Map, collectors map[string]subscriber.SubsChan, stopping <-chan struct{}) *Server {
	return &Server{
		subscribers: subs,
		logger:      logger,
		collectors:  collectors,
		stopping:    stopping,
		sendTimeout: defaultSendTimeout,
	}
}

// notifyCollectors sends the message to the collectors of the selected resource kinds, and returns the kinds of the
// notified ones. It gives up when the done channel is closed, and on shutdown, when the collectors stop reading.
func (s *Server) notifyCollectors(kinds map[string]string, msg subscriber.Message, done <-chan struct{}) map[string]string {
	notified := make(map[string]string, len(kinds))
	for resource := range kinds {
		collector, ok := s.collectors[resource]
		if !ok {
			continue
		}
		select {
		case collector <- msg:
			notified[resource] = ""
		case <-done:
			return notified
		case <-s.stopping:
			return notified
		}
	}
	return notified
}

// Watch accepts a Selector and returns a stream of metadata to the client. On each watch it creates a Connection
// for the client and stores it for later use by the broker. On each new watch it triggers the dispatch of existing
// metadata to the subscriber for each watched resource.
func (s *Server) Watch(selector *Selector, stream Metadata_WatchServer) error {
	// For each new subscriber we generate an UID.
	UID := string(uuid.NewUUID())
	s.logger.Info("received watch request", "node", selector.NodeName, "subscriber UID", UID)

	connection := newConnection(selector)
	// Close the connection when the client leaves.
	defer context.AfterFunc(stream.Context(), func() { connection.Close(nil) })()

	msg := subscriber.Message{
		NodeName: selector.NodeName,
		UID:      UID,
		Reason:   subscriber.Subscribed,
	}

	s.subscribers.Store(UID, connection)
	// Started before notifying the collectors: they may send events while others are still being notified.
	go connection.send(stream, s.sendTimeout)
	subscribers.Inc()
	s.logger.Info("starting initial event sync", "node", selector.NodeName, "subscriber UID", UID)
	notified := s.notifyCollectors(selector.ResourceKinds, msg, connection.done)

	<-connection.done
	err := connection.err
	switch {
	case err == nil:
		s.logger.Info("context canceled, closing connection", "subscriber", selector.NodeName, "subscriber UID", UID)
	case errors.Is(err, errSlowSubscriber):
		slowSubscriberDisconnects.Inc()
		fallthrough
	default:
		s.logger.Error(err, "closing connection", "subscriber", selector.NodeName, "subscriber UID", UID)
	}

	// Unsubscribe from all the collectors that know about the subscriber.
	s.subscribers.Delete(UID)
	msg.Reason = subscriber.Unsubscribed
	s.notifyCollectors(notified, msg, nil)
	s.logger.Info("stream deleted", "subscriber", selector.NodeName, "subscriber UID", UID)
	subscribers.Dec()
	return err
}
