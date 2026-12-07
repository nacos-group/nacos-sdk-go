package naming_client

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	nacosgrpc "github.com/nacos-group/nacos-sdk-go/v2/api/grpc"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/nacos_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/common/http_agent"
	"github.com/nacos-group/nacos-sdk-go/v2/common/remote/rpc/rpc_request"
	"github.com/nacos-group/nacos-sdk-go/v2/common/remote/rpc/rpc_response"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/types/known/anypb"
)

type subscriptionCacheServer struct {
	nacosgrpc.UnimplementedRequestServer
	nacosgrpc.UnimplementedBiRequestStreamServer
	mu              sync.Mutex
	subscribeCount  int
	failSubscribe   bool
	armRedo         bool
	streams         chan nacosgrpc.BiRequestStream_RequestBiStreamServer
	acks            chan string
	subscribePeers  chan string
	unsubscribeSent chan struct{}
	releaseCancel   chan struct{}
	cancelOnce      sync.Once
	redoHeld        chan subscriptionCacheBarrier
	redoContext     context.Context
	releaseRedo     chan struct{}
	redoOnce        sync.Once
	stop            chan struct{}
	port            int
}

type subscriptionCacheBarrier struct {
	peer string
	ctx  context.Context
}

func subscriptionCachePayload(kind string, body interface{}) *nacosgrpc.Payload {
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return &nacosgrpc.Payload{Metadata: &nacosgrpc.Metadata{Type: kind}, Body: &anypb.Any{Value: data}}
}

func subscriptionCacheService(ref int) model.Service {
	return model.Service{Name: "cache-service", GroupName: "DEFAULT_GROUP", LastRefTime: uint64(ref),
		Hosts: []model.Instance{{Ip: "127.0.0.1", Port: uint64(8080 + ref), Healthy: true, Enable: true, Weight: 1, ClusterName: "DEFAULT"}}}
}

func (s *subscriptionCacheServer) Request(ctx context.Context, in *nacosgrpc.Payload) (*nacosgrpc.Payload, error) {
	ok := &rpc_response.Response{Success: true, ResultCode: 200}
	switch in.Metadata.Type {
	case "ServerCheckRequest":
		p, _ := peer.FromContext(ctx)
		return subscriptionCachePayload("ServerCheckResponse", &rpc_response.ServerCheckResponse{Response: ok, ConnectionId: p.Addr.String()}), nil
	case "HealthCheckRequest":
		return subscriptionCachePayload("HealthCheckResponse", &rpc_response.HealthCheckResponse{Response: ok}), nil
	case "InstanceRequest":
		s.mu.Lock()
		armed := s.armRedo
		s.mu.Unlock()
		if armed {
			p, _ := peer.FromContext(ctx)
			select {
			case s.redoHeld <- subscriptionCacheBarrier{peer: p.Addr.String(), ctx: ctx}:
			case <-s.stop:
				return nil, context.Canceled
			}
			select {
			case <-s.releaseRedo:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-s.stop:
				return nil, context.Canceled
			}
		}
		return subscriptionCachePayload("InstanceResponse", &rpc_response.InstanceResponse{Response: ok}), nil
	case "SubscribeServiceRequest":
		var request rpc_request.SubscribeServiceRequest
		if err := json.Unmarshal(in.Body.Value, &request); err != nil {
			return nil, err
		}
		if request.ServiceName != "cache-service" || request.GroupName != "DEFAULT_GROUP" || request.Clusters != "" {
			return nil, fmt.Errorf("unexpected subscription key: %+v", request)
		}
		if request.Subscribe {
			s.mu.Lock()
			s.subscribeCount++
			count, fail := s.subscribeCount, s.failSubscribe
			s.mu.Unlock()
			p, _ := peer.FromContext(ctx)
			select {
			case s.subscribePeers <- p.Addr.String():
			case <-s.stop:
				return nil, context.Canceled
			}
			if fail {
				return subscriptionCachePayload("SubscribeServiceResponse", &rpc_response.SubscribeServiceResponse{
					Response: &rpc_response.Response{Success: false, ResultCode: 500, ErrorCode: 500, Message: "subscribe rejected"}}), nil
			}
			return subscriptionCachePayload("SubscribeServiceResponse", &rpc_response.SubscribeServiceResponse{Response: ok, ServiceInfo: subscriptionCacheService(count)}), nil
		}
		select {
		case s.unsubscribeSent <- struct{}{}:
		case <-s.stop:
			return nil, context.Canceled
		}
		select {
		case <-s.releaseCancel:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.stop:
			return nil, context.Canceled
		}
		return subscriptionCachePayload("SubscribeServiceResponse", &rpc_response.SubscribeServiceResponse{Response: ok}), nil
	default:
		return nil, fmt.Errorf("unexpected request: %s", in.Metadata.Type)
	}
}

func (s *subscriptionCacheServer) RequestBiStream(stream nacosgrpc.BiRequestStream_RequestBiStreamServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.Metadata.Type != "ConnectionSetupRequest" {
		return fmt.Errorf("unexpected stream setup: %s", first.Metadata.Type)
	}
	select {
	case s.streams <- stream:
	case <-s.stop:
		return context.Canceled
	}
	for {
		payload, err := stream.Recv()
		if err != nil {
			return err
		}
		var response rpc_response.Response
		if err := json.Unmarshal(payload.Body.Value, &response); err != nil {
			return err
		}
		if (payload.Metadata.Type != "NotifySubscriberResponse" && payload.Metadata.Type != "ConnectResetResponse") || response.ResultCode != 200 {
			return fmt.Errorf("unexpected push acknowledgement: %+v", payload)
		}
		select {
		case s.acks <- response.RequestId:
		case <-s.stop:
			return context.Canceled
		}
	}
}

func subscriptionCacheWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server event")
		var zero T
		return zero
	}
}

func (s *subscriptionCacheServer) reset(t *testing.T, stream nacosgrpc.BiRequestStream_RequestBiStreamServer) nacosgrpc.BiRequestStream_RequestBiStreamServer {
	t.Helper()
	request := &rpc_request.ConnectResetRequest{InternalRequest: rpc_request.NewInternalRequest(), ServerIp: "127.0.0.1", ServerPort: fmt.Sprint(s.port)}
	request.RequestId = "reset"
	require.NoError(t, stream.Send(subscriptionCachePayload("ConnectResetRequest", request)))
	require.Equal(t, "reset", subscriptionCacheWait(t, s.acks))
	return subscriptionCacheWait(t, s.streams)
}

func (s *subscriptionCacheServer) push(t *testing.T, stream nacosgrpc.BiRequestStream_RequestBiStreamServer, ref int) {
	t.Helper()
	request := &rpc_request.NotifySubscriberRequest{NamingRequest: rpc_request.NewNamingRequest("public", "cache-service", "DEFAULT_GROUP"), ServiceInfo: subscriptionCacheService(ref)}
	request.RequestId = fmt.Sprintf("push-%d", ref)
	require.NoError(t, stream.Send(subscriptionCachePayload("NotifySubscriberRequest", request)))
	require.Equal(t, request.RequestId, subscriptionCacheWait(t, s.acks))
}

func (s *subscriptionCacheServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscribeCount
}

func newSubscriptionCacheClient(t *testing.T) (*NamingClient, *subscriptionCacheServer, nacosgrpc.BiRequestStream_RequestBiStreamServer) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &subscriptionCacheServer{streams: make(chan nacosgrpc.BiRequestStream_RequestBiStreamServer, 4), acks: make(chan string, 16),
		subscribePeers: make(chan string, 32), unsubscribeSent: make(chan struct{}, 8), releaseCancel: make(chan struct{}),
		redoHeld: make(chan subscriptionCacheBarrier, 8), releaseRedo: make(chan struct{}), stop: make(chan struct{}), port: listener.Addr().(*net.TCPAddr).Port}
	server := grpc.NewServer()
	nacosgrpc.RegisterRequestServer(server, s)
	nacosgrpc.RegisterBiRequestStreamServer(server, s)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { close(s.stop); server.Stop() })
	nc := &nacos_client.NacosClient{}
	require.NoError(t, nc.SetClientConfig(constant.ClientConfig{TimeoutMs: 10000, NamespaceId: "public", CacheDir: t.TempDir(),
		LogDir: t.TempDir(), LogLevel: "error", NotLoadCacheAtStart: true, UpdateCacheWhenEmpty: true, AsyncUpdateService: false}))
	require.NoError(t, nc.SetServerConfig([]constant.ServerConfig{{IpAddr: "127.0.0.1", Port: uint64(s.port), GrpcPort: uint64(s.port)}}))
	require.NoError(t, nc.SetHttpAgent(&http_agent.HttpAgent{}))
	client, err := NewNamingClient(nc)
	require.NoError(t, err)
	t.Cleanup(client.CloseClient)
	stream := subscriptionCacheWait(t, s.streams)
	success, err := client.RegisterInstance(vo.RegisterInstanceParam{ServiceName: "redo-barrier", GroupName: "DEFAULT_GROUP", Ip: "127.0.0.1", Port: 8181, Ephemeral: true})
	require.NoError(t, err)
	require.True(t, success)
	s.mu.Lock()
	s.armRedo = true
	s.mu.Unlock()
	stream = s.reset(t, stream)
	p, _ := peer.FromContext(stream.Context())
	// Hold unrelated instance redo so startup recovery cannot refill the target cache.
	for {
		barrier := subscriptionCacheWait(t, s.redoHeld)
		if barrier.peer != p.Addr.String() {
			continue
		}
		require.NoError(t, barrier.ctx.Err())
		s.redoContext = barrier.ctx
		t.Cleanup(func() {
			select {
			case <-s.releaseRedo:
				return
			default:
			}
			require.NoError(t, barrier.ctx.Err(), "redo barrier expired before scenario completion")
			deadline, ok := barrier.ctx.Deadline()
			require.True(t, ok)
			require.True(t, time.Now().Before(deadline))
		})
		break
	}
	return client, s, stream
}

func subscriptionCacheParam(s *subscriptionCacheServer, calls chan<- struct{}) *vo.SubscribeParam {
	return &vo.SubscribeParam{ServiceName: "cache-service", GroupName: "DEFAULT_GROUP", SubscribeCallback: func([]model.Instance, error) {
		select {
		case calls <- struct{}{}:
		case <-s.stop:
		}
	}}
}

func callSubscriptionCacheEntry(t *testing.T, client *NamingClient, entry string, param *vo.SubscribeParam) error {
	t.Helper()
	switch entry {
	case "Subscribe":
		return client.Subscribe(param)
	case "GetService":
		service, err := client.GetService(vo.GetServiceParam{ServiceName: "cache-service"})
		if err == nil {
			require.Len(t, service.Hosts, 1)
		}
		return err
	case "SelectAllInstances":
		instances, err := client.SelectAllInstances(vo.SelectAllInstancesParam{ServiceName: "cache-service"})
		if err == nil {
			require.Len(t, instances, 1)
		}
		return err
	case "SelectInstances":
		instances, err := client.SelectInstances(vo.SelectInstancesParam{ServiceName: "cache-service", HealthyOnly: true})
		if err == nil {
			require.Len(t, instances, 1)
		}
		return err
	case "SelectOneHealthyInstance":
		instance, err := client.SelectOneHealthyInstance(vo.SelectOneHealthInstanceParam{ServiceName: "cache-service"})
		if err == nil {
			require.NotNil(t, instance)
		}
		return err
	default:
		t.Fatalf("unknown entry: %s", entry)
		return nil
	}
}

func TestNamingClient_StableSubscriptionCache(t *testing.T) {
	client, s, stream := newSubscriptionCacheClient(t)
	oldCalls := make(chan struct{}, 8)
	require.NoError(t, client.Subscribe(subscriptionCacheParam(s, oldCalls)))
	require.True(t, client.serviceProxy.IsSubscribed("cache-service", "DEFAULT_GROUP", ""))
	initial := s.count()
	newCalls := make(chan struct{}, 8)
	for _, entry := range []string{"Subscribe", "GetService", "SelectAllInstances", "SelectInstances", "SelectOneHealthyInstance"} {
		require.NoError(t, callSubscriptionCacheEntry(t, client, entry, subscriptionCacheParam(s, newCalls)))
	}
	require.Equal(t, initial, s.count(), "stable cache reuse must not send another subscription")
	for len(oldCalls) > 0 {
		<-oldCalls
	}
	s.push(t, stream, 10)
	subscriptionCacheWait(t, oldCalls)
	subscriptionCacheWait(t, newCalls)
}

func TestNamingClient_CacheRefillRestoresSubscriptionIntent(t *testing.T) {
	for _, entry := range []string{"Subscribe", "GetService", "SelectAllInstances", "SelectInstances", "SelectOneHealthyInstance"} {
		t.Run(entry, func(t *testing.T) {
			for _, fail := range []bool{false, true} {
				name := "success"
				if fail {
					name = "rejected"
				}
				t.Run(name, func(t *testing.T) {
					client, s, stream := newSubscriptionCacheClient(t)
					oldCalls := make(chan struct{}, 8)
					old := subscriptionCacheParam(s, oldCalls)
					require.NoError(t, client.Subscribe(old))
					require.True(t, client.serviceProxy.IsSubscribed("cache-service", "DEFAULT_GROUP", ""))
					initial := s.count()
					for len(oldCalls) > 0 {
						<-oldCalls
					}
					cancelDone := make(chan error, 1)
					go func() { cancelDone <- client.Unsubscribe(old) }()
					t.Cleanup(func() { s.cancelOnce.Do(func() { close(s.releaseCancel) }) })
					subscriptionCacheWait(t, s.unsubscribeSent)
					_, cached := client.serviceInfoHolder.GetServiceInfo("cache-service", "DEFAULT_GROUP", "")
					require.False(t, cached)
					require.False(t, client.serviceInfoHolder.IsSubscribed("DEFAULT_GROUP@@cache-service", ""))
					s.push(t, stream, 10)
					_, cached = client.serviceInfoHolder.GetServiceInfo("cache-service", "DEFAULT_GROUP", "")
					require.True(t, cached)
					require.Empty(t, oldCalls)
					s.mu.Lock()
					s.failSubscribe = fail
					s.mu.Unlock()
					newCalls := make(chan struct{}, 8)
					err := callSubscriptionCacheEntry(t, client, entry, subscriptionCacheParam(s, newCalls))
					if fail && entry == "Subscribe" {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
					require.Equal(t, initial+1, s.count(), "refilled cache must not bypass the newer subscription intent")
					s.cancelOnce.Do(func() { close(s.releaseCancel) })
					require.NoError(t, subscriptionCacheWait(t, cancelDone))
					require.Equal(t, !fail, client.serviceProxy.IsSubscribed("cache-service", "DEFAULT_GROUP", ""), "only a successful new subscription may reuse cache")
					if entry == "Subscribe" {
						require.True(t, client.serviceInfoHolder.IsSubscribed("DEFAULT_GROUP@@cache-service", ""))
					}
					s.mu.Lock()
					s.failSubscribe = false
					s.mu.Unlock()
					beforeRecovery := s.count()
					require.NoError(t, callSubscriptionCacheEntry(t, client, entry, subscriptionCacheParam(s, newCalls)))
					if fail {
						require.Equal(t, beforeRecovery+1, s.count(), "the next public call must retry a rejected subscription without reconnecting")
					} else {
						require.Equal(t, beforeRecovery, s.count())
					}
					require.True(t, client.serviceProxy.IsSubscribed("cache-service", "DEFAULT_GROUP", ""))
					recovered := s.count()
					require.NoError(t, callSubscriptionCacheEntry(t, client, entry, subscriptionCacheParam(s, newCalls)))
					require.Equal(t, recovered, s.count(), "stable recovery must reuse cache without another RPC")
					p, _ := peer.FromContext(stream.Context())
					for len(s.subscribePeers) > 0 {
						require.Equal(t, p.Addr.String(), <-s.subscribePeers)
					}
					require.Empty(t, s.streams, "public recovery must not replace the connection")
					require.NoError(t, s.redoContext.Err(), "redo barrier expired before restoring the subscription")
					deadline, ok := s.redoContext.Deadline()
					require.True(t, ok)
					require.True(t, time.Now().Before(deadline))
					s.redoOnce.Do(func() { close(s.releaseRedo) })
					stream = s.reset(t, stream)
					p, _ = peer.FromContext(stream.Context())
					for subscriptionCacheWait(t, s.subscribePeers) != p.Addr.String() {
					}
					require.Eventually(t, func() bool {
						return client.serviceProxy.IsSubscribed("cache-service", "DEFAULT_GROUP", "")
					}, 5*time.Second, time.Millisecond)
					if entry == "Subscribe" {
						s.push(t, stream, 20)
						subscriptionCacheWait(t, newCalls)
						require.Empty(t, oldCalls)
					}
				})
			}
		})
	}
}
