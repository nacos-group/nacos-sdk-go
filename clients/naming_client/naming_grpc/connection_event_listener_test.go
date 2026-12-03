package naming_grpc

import (
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client/naming_proxy"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
	"github.com/stretchr/testify/assert"
)

func TestSubscriberRedoRegisteredState(t *testing.T) {
	evListener := NewConnectionEventListener(nil)
	t.Cleanup(evListener.Stop)
	fullServiceName := util.GetGroupName("service-a", "group-a")
	key := util.GetServiceCacheKey(fullServiceName, "")

	evListener.CacheSubscriberForRedo(fullServiceName, "")
	assert.True(t, evListener.IsSubscriberCached(key))
	assert.False(t, evListener.IsSubscriberRegistered(key), "a cached redo intent must not be treated as a confirmed subscription")

	evListener.SubscriberRegistered(fullServiceName, "", evListener.ConnectionEpoch())
	assert.True(t, evListener.IsSubscriberRegistered(key))

	evListener.CacheSubscriberForRedo(fullServiceName, "")
	assert.False(t, evListener.IsSubscriberRegistered(key), "a new subscription must not borrow the old confirmation")

	// a removal that no unsubscribe asked for must not drop a subscribed entry
	evListener.RemoveSubscriberForRedo(fullServiceName, "")
	assert.True(t, evListener.IsSubscriberCached(key), "an entry claimed by a subscription must survive an unrelated removal")

	// a subscription started while the unsubscribe is in flight takes the entry
	// back, so the delayed unsubscribe response must not remove it
	evListener.SubscriberDeregistering(fullServiceName, "")
	evListener.CacheSubscriberForRedo(fullServiceName, "")
	evListener.RemoveSubscriberForRedo(fullServiceName, "")
	assert.True(t, evListener.IsSubscriberCached(key), "the delayed removal must keep the redo entry of the newer subscription")

	// the unsubscribe owns the entry again: the removal goes through
	evListener.SubscriberDeregistering(fullServiceName, "")
	evListener.RemoveSubscriberForRedo(fullServiceName, "")
	assert.False(t, evListener.IsSubscriberCached(key))
	assert.False(t, evListener.IsSubscriberRegistered(key))

	// confirming an entry that was never cached is a no-op
	evListener.SubscriberRegistered(fullServiceName, "", evListener.ConnectionEpoch())
	assert.False(t, evListener.IsSubscriberRegistered(key))
}

// TestSubscriberRedoOnDisconnect covers the regression from the second review:
// a subscription confirmed on a lost connection must become unconfirmed on
// disconnect, and a failed reconnect redo must remain unconfirmed so later
// reads keep retrying it.
func TestSubscriberRedoOnDisconnect(t *testing.T) {
	evListener := NewConnectionEventListener(nil)
	t.Cleanup(evListener.Stop)
	fullServiceName := util.GetGroupName("service-a", "group-a")
	key := util.GetServiceCacheKey(fullServiceName, "")

	// confirmed subscription on the live connection
	evListener.CacheSubscriberForRedo(fullServiceName, "")
	evListener.SubscriberRegistered(fullServiceName, "", evListener.ConnectionEpoch())
	assert.True(t, evListener.IsSubscriberRegistered(key))

	// connection lost: the confirmed state must be reset while the redo intent survives
	evListener.OnDisConnect()
	assert.True(t, evListener.IsSubscriberCached(key), "the redo intent must survive the disconnect for reconnect redo")
	assert.False(t, evListener.IsSubscriberRegistered(key), "a subscription confirmed on the lost connection must no longer be reported as subscribed")

	// reconnect redo fails: the entry stays cached but unconfirmed
	evListener.CacheSubscriberForRedo(fullServiceName, "")
	assert.False(t, evListener.IsSubscriberRegistered(key), "a failed redo must remain unconfirmed so later reads retry")

	// redo eventually succeeds: confirmed again
	evListener.SubscriberRegistered(fullServiceName, "", evListener.ConnectionEpoch())
	assert.True(t, evListener.IsSubscriberRegistered(key))
}

// TestSubscriberRegistered_StaleConnectionResponseIgnored covers the race the
// async redo makes reachable: a subscribe response can arrive after the
// connection it was sent on is gone, and must not confirm the subscription on
// the new connection, otherwise later reads would skip re-subscribing it.
func TestSubscriberRegistered_StaleConnectionResponseIgnored(t *testing.T) {
	evListener := NewConnectionEventListener(nil)
	t.Cleanup(evListener.Stop)
	fullServiceName := util.GetGroupName("service-a", "group-a")
	key := util.GetServiceCacheKey(fullServiceName, "")

	evListener.CacheSubscriberForRedo(fullServiceName, "")
	connectionEpochWhenRequest := evListener.ConnectionEpoch()

	// the connection is lost while the subscribe request is in flight
	evListener.OnDisConnect()

	evListener.SubscriberRegistered(fullServiceName, "", connectionEpochWhenRequest)
	assert.False(t, evListener.IsSubscriberRegistered(key),
		"a response from the lost connection must not confirm the subscription")

	// a response from the current connection confirms it
	evListener.SubscriberRegistered(fullServiceName, "", evListener.ConnectionEpoch())
	assert.True(t, evListener.IsSubscriberRegistered(key))
}

func TestRedoSubscribe(t *testing.T) {
	t.Skip("Skipping test,It failed due to a previous commit and is difficult to modify because of the use of struct type assertions in the code.")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockProxy := naming_proxy.NewMockINamingProxy(ctrl)
	evListener := NewConnectionEventListener(mockProxy)

	cases := []struct {
		serviceName string
		groupName   string
		clusters    string
	}{
		{"service-a", "group-a", ""},
		{"service-b", "group-b", "cluster-b"},
	}

	for _, v := range cases {
		fullServiceName := util.GetGroupName(v.serviceName, v.groupName)
		evListener.CacheSubscriberForRedo(fullServiceName, v.clusters)
		mockProxy.EXPECT().Subscribe(v.serviceName, v.groupName, v.clusters)
		evListener.redoSubscribe()
		evListener.RemoveSubscriberForRedo(fullServiceName, v.clusters)
	}
}
