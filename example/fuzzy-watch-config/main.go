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
	"github.com/nacos-group/nacos-sdk-go/v3/clients/config_client"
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

	client, err := clients.NewConfigClient(vo.NacosClientParam{ClientConfig: &cc, ServerConfigs: sc})
	if err != nil {
		panic(err)
	}

	// FuzzyWatchConfig reports changes to the SET of configs matching the
	// pattern: ADD_CONFIG when a config starts matching, DELETE_CONFIG when it
	// stops existing. Content changes of an already-matched config are NOT
	// delivered here - use ListenConfig for that.
	handle, err := client.FuzzyWatchConfig(&vo.ConfigFuzzyWatchParam{
		DataIdPattern: "demo*", // exact / "*" / "prefix*" / "*suffix" / "*contains*"
		Group:         "DEFAULT_GROUP",
		OnChange: func(event model.ConfigFuzzyWatchChangeEvent) {
			fmt.Printf("[fuzzy watch] %s %s/%s\n", event.ChangedType, event.Group, event.DataId)
		},
		OnLoadEvent: func(event model.ConfigFuzzyWatchLoadEvent) {
			fmt.Printf("[fuzzy watch] pattern hit a server capacity limit: %d\n", event.ErrorCode)
		},
	})
	if err != nil {
		// Nacos 2.x servers do not advertise the fuzzyWatch ability.
		if errors.Is(err, config_client.ErrConfigFuzzyWatchNotSupported) {
			fmt.Println("the connected nacos server does not support fuzzy watch (requires 3.x)")
			return
		}
		panic(err)
	}

	// MatchedGroupKeys blocks until the initial sync finishes, then returns
	// the configs that currently match.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := handle.MatchedGroupKeys(ctx)
	if err != nil {
		fmt.Printf("initial sync failed: %v\n", err)
	} else {
		fmt.Printf("currently matching configs: %v\n", keys)
	}

	// Keep the watcher alive for a while; callbacks run on the client's
	// dispatch goroutine, never on the caller's.
	time.Sleep(30 * time.Second)

	// Cancel removes only this watcher; the server-side CANCEL is sent by the
	// client's background reconciler once the last watcher of the pattern is
	// gone.
	handle.Cancel()
}
