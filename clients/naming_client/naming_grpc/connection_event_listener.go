/*
 * Copyright 1999-2020 Alibaba Group Holding Ltd.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package naming_grpc

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client/naming_proxy"

	"github.com/nacos-group/nacos-sdk-go/v2/clients/cache"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/common/logger"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
)

type ConnectionEventListener struct {
	clientProxy              naming_proxy.INamingProxy
	registeredInstanceCached cache.ConcurrentMap
	subscribes               cache.ConcurrentMap
	// subscribesMu makes the intent transition and the conditional removal of a
	// subscriber redo entry atomic, so a subscription started while an
	// unsubscribe response is in flight can never be removed by that response.
	subscribesMu sync.Mutex
	// redoTrigger holds at most one pending redo run, so repeated connection
	// events merge instead of queueing one redo pass per event.
	redoTrigger chan struct{}
	redoStop    chan struct{}
	stopOnce    sync.Once
	// connectionEpoch identifies the current connection generation. It is
	// incremented on every connect and disconnect, so a subscribe response that
	// arrives after the connection it was sent on is gone can be told apart from
	// a response on the current connection. It aligns with the Java SDK
	// NamingGrpcRedoService.connectionEpoch.
	connectionEpoch atomic.Uint64
	// redoRunHook is called by the scheduler after each redo run; tests use it
	// to wait for a run to finish. It is nil in production.
	redoRunHook func()
}

func NewConnectionEventListener(clientProxy naming_proxy.INamingProxy) *ConnectionEventListener {
	listener := &ConnectionEventListener{
		clientProxy:              clientProxy,
		registeredInstanceCached: cache.NewConcurrentMap(),
		subscribes:               cache.NewConcurrentMap(),
		redoTrigger:              make(chan struct{}, 1),
		redoStop:                 make(chan struct{}),
	}
	go listener.runRedoScheduler()
	return listener
}

// OnConnected only signals the redo scheduler. The redo rpcs run on the
// scheduler goroutine, so a slow redo request cannot delay the connection
// events that arrive after it.
func (c *ConnectionEventListener) OnConnected() {
	if c.stopped() {
		return
	}
	c.connectionEpoch.Add(1)
	select {
	case c.redoTrigger <- struct{}{}:
	default:
	}
}

// stopped reports whether the scheduler has been stopped.
func (c *ConnectionEventListener) stopped() bool {
	select {
	case <-c.redoStop:
		return true
	default:
		return false
	}
}

// ConnectionEpoch returns the current connection generation. Callers snapshot it
// right before sending a subscribe request and pass it back to
// SubscriberRegistered, so a response that arrives after the connection changed
// is discarded instead of confirming the subscription on the new connection.
func (c *ConnectionEventListener) ConnectionEpoch() uint64 {
	return c.connectionEpoch.Load()
}

func (c *ConnectionEventListener) runRedoScheduler() {
	for {
		select {
		case <-c.redoStop:
			return
		case <-c.redoTrigger:
		}
		select {
		case <-c.redoStop:
			return
		default:
		}
		c.redoSubscribe()
		c.redoRegisterEachService()
		if c.redoRunHook != nil {
			c.redoRunHook()
		}
	}
}

// Stop ends the redo scheduler: a later connection event becomes a no-op and a
// run in flight stops after the rpc it is waiting on. It does not wait for the
// scheduler goroutine, aligning with the Java SDK NamingGrpcRedoService.shutdown
// (shutdownNow), because that goroutine delivers the subscriber callbacks and
// one of them may close the client itself.
func (c *ConnectionEventListener) Stop() {
	c.stopOnce.Do(func() {
		close(c.redoStop)
	})
}

func (c *ConnectionEventListener) OnDisConnect() {
	c.SubscriberOnDisconnect()
}

// SubscriberOnDisconnect resets the confirmed state of every cached subscriber
// redo entry, aligning with the Java SDK NamingGrpcRedoService onDisConnect:
// subscriptions confirmed on the lost connection become unconfirmed, so the
// reconnect redo retries them and IsSubscriberRegistered no longer reports
// them as subscribed.
func (c *ConnectionEventListener) SubscriberOnDisconnect() {
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	// A subscribe response that arrives after this point belongs to the lost
	// connection, so it must not confirm the subscription again.
	c.connectionEpoch.Add(1)
	for _, key := range c.subscribes.Keys() {
		if entry, ok := c.subscribes.Get(key); ok {
			if redoEntry, ok := entry.(*subscriberRedoEntry); ok {
				redoEntry.registered.Store(false)
				redoEntry.previouslyRegistered = false
			}
		}
	}
}

// subscriberRedoAction is what the reconnect replay does with one subscriber redo
// entry, mirroring the actions the Java SDK RedoData.getRedoType selects between.
type subscriberRedoAction int

const (
	// subscribeSkip has nothing to replay, because the entry is already gone.
	subscribeSkip subscriberRedoAction = iota
	// subscribeRegister re-establishes a subscription the user still wants.
	subscribeRegister
	// subscribeUnregister continues an unsubscribe the user still wants, since the
	// server holds that subscription on the current connection.
	subscribeUnregister
	// subscribeClear drops the redo entry: the user does not want the subscription
	// and the lost connection already removed it from the server.
	subscribeClear
)

// redoAction reads the state of one redo entry under subscribesMu. The replay
// only reads the intent the user last set and never writes it back, so it cannot
// outvote an unsubscribe that is still in flight; the Java SDK keeps the same
// separation by replaying through doSubscribe/doUnsubscribe instead of the public
// subscribe/unsubscribe entries.
func (c *ConnectionEventListener) redoAction(key string) subscriberRedoAction {
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	entry, ok := c.subscribes.Get(key)
	if !ok {
		return subscribeSkip
	}
	redoEntry, ok := entry.(*subscriberRedoEntry)
	if !ok {
		return subscribeSkip
	}
	// A wanted subscription is always replayed: the confirmed flag can lag behind
	// the server when a subscribe response is lost, so it cannot be trusted to
	// skip a re-subscribe.
	if redoEntry.expectedRegistered.Load() {
		return subscribeRegister
	}
	if redoEntry.registered.Load() || redoEntry.previouslyRegistered {
		return subscribeUnregister
	}
	return subscribeClear
}

func (c *ConnectionEventListener) redoSubscribe() {
	grpcProxy, ok := c.clientProxy.(*NamingGrpcProxy)
	if !ok {
		logger.Error("redo subscribe clientProxy type error")
		return
	}
	for _, key := range c.subscribes.Keys() {
		// a stopped scheduler abandons the remaining entries, so closing the
		// client does not wait for the whole replay
		if c.stopped() {
			return
		}
		info := strings.Split(key, constant.SERVICE_INFO_SPLITER)
		groupName, serviceName, clusters := info[0], info[1], ""
		if len(info) > 2 {
			clusters = info[2]
		}
		switch c.redoAction(key) {
		case subscribeRegister:
			service, err := grpcProxy.doSubscribe(serviceName, groupName, clusters)
			if err != nil {
				logger.Warnf("redo subscribe service:%s failed:%+v", serviceName, err)
				continue
			}
			grpcProxy.serviceInfoHolder.ProcessService(&service)
		case subscribeUnregister:
			if err := grpcProxy.doUnsubscribe(serviceName, groupName, clusters); err != nil {
				logger.Warnf("redo unsubscribe service:%s failed:%+v", serviceName, err)
			}
		case subscribeClear:
			c.RemoveSubscriberForRedo(util.GetGroupName(serviceName, groupName), clusters)
		}
	}
}

func (c *ConnectionEventListener) redoRegisterEachService() {
	for k, v := range c.registeredInstanceCached.Items() {
		// a stopped scheduler abandons the remaining entries
		if c.stopped() {
			return
		}
		info := strings.Split(k, constant.SERVICE_INFO_SPLITER)
		serviceName := info[1]
		groupName := info[0]
		if instance, ok := v.(model.Instance); ok {
			if _, err := c.clientProxy.RegisterInstance(serviceName, groupName, instance); err != nil {
				logger.Warnf("redo register service:%s groupName:%s faild:%s", info[1], info[0], err.Error())
				continue
			}
		}
		if instances, ok := v.([]model.Instance); ok {
			if _, err := c.clientProxy.BatchRegisterInstance(serviceName, groupName, instances); err != nil {
				logger.Warnf("redo batch register service:%s groupName:%s faild:%s", info[1], info[0], err.Error())
				continue
			}
		}
	}
}

func (c *ConnectionEventListener) CacheInstanceForRedo(serviceName, groupName string, instance model.Instance) {
	key := util.GetGroupName(serviceName, groupName)
	c.registeredInstanceCached.Set(key, instance)
}

func (c *ConnectionEventListener) CacheInstancesForRedo(serviceName, groupName string, instances []model.Instance) {
	key := util.GetGroupName(serviceName, groupName)
	c.registeredInstanceCached.Set(key, instances)
}

func (c *ConnectionEventListener) RemoveInstanceForRedo(serviceName, groupName string, instance model.Instance) {
	key := util.GetGroupName(serviceName, groupName)
	_, ok := c.registeredInstanceCached.Get(key)
	if !ok {
		return
	}
	c.registeredInstanceCached.Remove(key)
}

// subscriberRedoEntry tracks a cached subscription redo intent along with
// whether the subscription has been confirmed by the server. It aligns with
// the Java SDK SubscriberRedoData: the redo intent is cached before the
// subscribe request is sent, while the registered state is only confirmed
// after a successful subscribe response.
type subscriberRedoEntry struct {
	registered atomic.Bool
	// previouslyRegistered preserves same-connection cancel retries without confirming a new subscribe; guarded by subscribesMu.
	previouslyRegistered bool
	// expectedRegistered records the current intent for this entry: true when
	// the latest request was a subscribe, false when an unsubscribe is in
	// flight. It aligns with the Java SDK SubscriberRedoData.expectedRegistered,
	// which tells a delayed unsubscribe response whether the entry still
	// belongs to that unsubscribe. Only Subscribe and Unsubscribe change it, the
	// reconnect replay just reads it, so a replay can never outvote the user.
	expectedRegistered atomic.Bool
}

func (c *ConnectionEventListener) CacheSubscriberForRedo(fullServiceName, clusters string) {
	key := util.GetServiceCacheKey(fullServiceName, clusters)
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	redoEntry := &subscriberRedoEntry{}
	if entry, ok := c.subscribes.Get(key); ok {
		if previousEntry, ok := entry.(*subscriberRedoEntry); ok {
			redoEntry.previouslyRegistered = previousEntry.registered.Load() || previousEntry.previouslyRegistered
		}
	}
	redoEntry.expectedRegistered.Store(true)
	c.subscribes.Set(key, redoEntry)
}

func (c *ConnectionEventListener) IsSubscriberCached(key string) bool {
	_, ok := c.subscribes.Get(key)
	return ok
}

// SubscriberRegistered marks the cached redo entry as confirmed after a
// successful subscribe response. connectionEpochWhenRequest is the connection
// generation snapshot taken before the request was sent: when the connection has
// changed by the time the response arrives, the response belongs to a lost
// connection and must not overwrite the unconfirmed state set by
// SubscriberOnDisconnect, aligning with the Java SDK
// NamingGrpcRedoService.instanceRegistered epoch handling.
func (c *ConnectionEventListener) SubscriberRegistered(fullServiceName, clusters string, connectionEpochWhenRequest uint64) {
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	if connectionEpochWhenRequest != c.connectionEpoch.Load() {
		logger.Warnf("connection changed when subscribing service:%s, ignore stale result (epoch %d -> %d) and wait for redo",
			fullServiceName, connectionEpochWhenRequest, c.connectionEpoch.Load())
		return
	}
	if entry, ok := c.subscribes.Get(util.GetServiceCacheKey(fullServiceName, clusters)); ok {
		if redoEntry, ok := entry.(*subscriberRedoEntry); ok {
			redoEntry.registered.Store(true)
		}
	}
}

// IsSubscriberRegistered reports whether the subscription has been confirmed
// by the server. A redo entry cached before a failed subscribe request is
// not considered registered.
func (c *ConnectionEventListener) IsSubscriberRegistered(key string) bool {
	entry, ok := c.subscribes.Get(key)
	if !ok {
		return false
	}
	redoEntry, ok := entry.(*subscriberRedoEntry)
	return ok && redoEntry.registered.Load()
}

// SubscriberDeregistering marks the cached redo entry as being unsubscribed.
// It is called before the unsubscribe request is sent, aligning with the Java
// SDK NamingGrpcRedoService.subscriberDeregister, so that a later successful
// unsubscribe response only removes the entry if no new subscription has taken
// it over in the meantime.
func (c *ConnectionEventListener) SubscriberDeregistering(fullServiceName, clusters string) {
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	if entry, ok := c.subscribes.Get(util.GetServiceCacheKey(fullServiceName, clusters)); ok {
		if redoEntry, ok := entry.(*subscriberRedoEntry); ok {
			redoEntry.expectedRegistered.Store(false)
		}
	}
}

func (c *ConnectionEventListener) RemoveSubscriberForRedo(fullServiceName, clusters string) {
	key := util.GetServiceCacheKey(fullServiceName, clusters)
	c.subscribesMu.Lock()
	defer c.subscribesMu.Unlock()
	entry, ok := c.subscribes.Get(key)
	if !ok {
		return
	}
	redoEntry, ok := entry.(*subscriberRedoEntry)
	// The entry belongs to a newer subscription, so this delayed unsubscribe
	// response must not remove it: the entry is what restores that subscription
	// when the connection is re-established.
	if !ok || redoEntry.expectedRegistered.Load() {
		return
	}
	c.subscribes.Remove(key)
}
