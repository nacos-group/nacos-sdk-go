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

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nacos-group/nacos-sdk-go/v3/clients"
	"github.com/nacos-group/nacos-sdk-go/v3/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v3/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v3/model"
	"github.com/nacos-group/nacos-sdk-go/v3/vo"
)

func main() {
	sc := []constant.ServerConfig{
		*constant.NewServerConfig("127.0.0.1", 8848, constant.WithContextPath("/nacos")),
	}
	cc := *constant.NewClientConfig(
		constant.WithNamespaceId(""),
		constant.WithTimeoutMs(5000),
		constant.WithNotLoadCacheAtStart(true),
		constant.WithLogDir("/tmp/nacos/log"),
		constant.WithCacheDir("/tmp/nacos/cache"),
		constant.WithLogLevel("info"),
	)

	client, err := clients.NewNamingClient(vo.NacosClientParam{ClientConfig: &cc, ServerConfigs: sc})
	if err != nil {
		panic(err)
	}

	// FuzzyWatch reports changes to the SET of services matching the pattern:
	// ADD_SERVICE when a service starts matching, DELETE_SERVICE when it goes
	// away. Instance-level changes of a service already being watched are
	// delivered by Subscribe instead.
	handle, err := client.FuzzyWatch(&vo.FuzzyWatchParam{
		ServiceNamePattern: "demo*", // exact / "*" / "prefix*" / "*suffix" / "*contains*"
		GroupNamePattern:   "DEFAULT_GROUP",
		WatchCallback: func(event model.FuzzyWatchChangeEvent) {
			fmt.Printf("[fuzzy watch] %s %s/%s\n", event.ChangedType, event.GroupName, event.ServiceName)
		},
		OnLoadEvent: func(event model.FuzzyWatchLoadEvent) {
			fmt.Printf("[fuzzy watch] pattern hit a server capacity limit: %d\n", event.ErrorCode)
		},
	})
	if err != nil {
		// Nacos 2.x servers do not advertise the fuzzyWatch ability.
		if errors.Is(err, naming_client.ErrFuzzyWatchNotSupported) {
			fmt.Println("the connected nacos server does not support fuzzy watch (requires 3.x)")
			return
		}
		panic(err)
	}

	// MatchedServiceKeys blocks until the initial sync finishes, then returns
	// the services that currently match.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := handle.MatchedServiceKeys(ctx)
	if err != nil {
		fmt.Printf("initial sync failed: %v\n", err)
	} else {
		fmt.Printf("currently matching services: %v\n", keys)
	}

	// Keep the watcher alive for a while; callbacks run on the client's
	// dispatch goroutine, never on the caller's.
	time.Sleep(30 * time.Second)

	// Cancel removes only this watcher. The server-side CANCEL is sent by the
	// client's background reconciler once the last watcher of the pattern is
	// gone.
	handle.Cancel()
}
