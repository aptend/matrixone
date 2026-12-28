// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fileservice

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/matrixorigin/matrixone/pkg/logutil"
)

// ReadStartup belongs to one execution attempt on one CN. While peers
// rendezvous, let scans make progress without filling the shared request
// pool. A late or missing peer must not limit the rest of the query.
type ReadStartup struct {
	mu       sync.Mutex
	pending  int
	deadline time.Time
	slots    chan struct{}
	window   atomic.Pointer[readStartupWindow]
	probe    struct {
		published, waves             int
		drained                      time.Duration
		requests, contended, granted atomic.Int64
	}
}

type readStartupWindow struct {
	done   <-chan struct{}
	cancel context.CancelFunc
}

type readStartupKey struct{}

// WithReadStartup shares the budget with child pipelines. A nil budget
// detaches a branch that runs as a separate generation.
func WithReadStartup(ctx context.Context, s *ReadStartup) context.Context {
	if s == nil && ReadStartupFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, readStartupKey{}, s)
}

func ReadStartupFromContext(ctx context.Context) *ReadStartup {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(readStartupKey{}).(*ReadStartup)
	return s
}

// Add counts one published receiver. All waves share the same deadline,
// bounded by one default pipeline connection budget, not one per fragment.
func (s *ReadStartup) Add() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending++
	s.probe.published++
	if s.pending != 1 {
		return
	}
	if s.slots == nil {
		s.slots = make(chan struct{}, minRequestRoom)
		s.deadline = time.Now().Add(5 * time.Second)
		// Lab build only. One aggregate after the window; never log under
		// the UUID map or startup lock, or include any user identifiers.
		start := s.deadline.Add(-5 * time.Second)
		time.AfterFunc(5100*time.Millisecond, func() {
			s.mu.Lock()
			published, waves, pending, drained := s.probe.published, s.probe.waves, s.pending, s.probe.drained
			s.mu.Unlock()
			logutil.Infof("startup-probe-v1 start_ms=%d publications=%d windows=%d pending=%d last_zero_us=%d requests=%d contended=%d granted=%d",
				start.UnixMilli(), published, waves, pending, drained.Microseconds(),
				s.probe.requests.Load(), s.probe.contended.Load(), s.probe.granted.Load())
		})
	} else if time.Until(s.deadline) <= 0 {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), s.deadline)
	s.probe.waves++
	s.window.Store(&readStartupWindow{done: ctx.Done(), cancel: cancel})
}

// Done retires a publication on first attachment or removal, not when
// the data stream drains.
func (s *ReadStartup) Done() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending--
	if s.pending == 0 {
		s.probe.drained = time.Since(s.deadline.Add(-5 * time.Second))
		if w := s.window.Swap(nil); w != nil {
			w.cancel()
		}
	}
}

func (s *ReadStartup) acquire(ctx context.Context, closed <-chan struct{}) (bool, error) {
	if s == nil {
		return false, nil
	}
	w := s.window.Load()
	if w == nil {
		return false, nil
	}
	select {
	case <-w.done:
		return false, nil
	default:
	}
	s.probe.requests.Add(1)
	select {
	case s.slots <- struct{}{}:
		s.probe.granted.Add(1)
		return true, nil
	default:
		s.probe.contended.Add(1)
	}
	select {
	case s.slots <- struct{}{}:
		s.probe.granted.Add(1)
		return true, nil
	case <-w.done:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-closed:
		return false, errServerClosed
	}
}

// Every registration wave uses the same pool. A permit can be returned
// after the startup window has closed or a new one has opened.
func (s *ReadStartup) release(held bool) {
	if held {
		<-s.slots
	}
}
