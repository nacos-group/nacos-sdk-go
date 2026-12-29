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

package util

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestSemaphorePermitReuse(t *testing.T) {
	s := NewSemaphore(2)
	s.Acquire()
	if got := s.AvailablePermits(); got != 1 {
		t.Fatalf("expected one remaining permit, got %d", got)
	}
	if !s.TryAcquire() || s.TryAcquire() {
		t.Fatal("only the last available permit should be acquired")
	}
	s.Release()
	if !s.TryAcquire() {
		t.Fatal("expected to reuse the released permit")
	}
	s.Release()
	s.Release()
	if got := s.AvailablePermits(); got != 2 {
		t.Fatalf("expected both permits back, got %d", got)
	}
}

func TestSemaphoreConcurrentTryAcquire(t *testing.T) {
	const capacity = 4
	s := NewSemaphore(capacity)
	var acquired atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if s.TryAcquire() {
				acquired.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	// Hold all permits until every contender has tried once.
	if got := acquired.Load(); got != capacity {
		t.Fatalf("expected %d successful acquisitions, got %d", capacity, got)
	}
	if got := s.AvailablePermits(); got != 0 {
		t.Fatalf("expected no available permits, got %d", got)
	}
}
