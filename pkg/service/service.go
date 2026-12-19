// Copyright 2026 Google LLC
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

// Package service coordinates the lifecycle of long-lived background loops and servers.
package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
)

// Service runs a background loop or server until ctx ends or an error occurs.
type Service interface {
	Run(ctx context.Context) error
}

// Func adapts a function to [Service].
type Func func(ctx context.Context) error

// Run invokes fn with ctx.
func (fn Func) Run(ctx context.Context) error { return fn(ctx) }

const httpShutdownTimeout = 5 * time.Second

// HTTPServer adapts srv serving on ln to [Service]. When ctx ends, Run shuts
// down srv gracefully with a 5-second timeout. If graceful shutdown fails, Run
// calls [http.Server.Close] to close stalled connections and returns the error.
// HTTPServer panics if srv or ln is nil.
func HTTPServer(srv *http.Server, ln net.Listener) Service {
	return httpServer(srv, ln, httpShutdownTimeout)
}

func httpServer(srv *http.Server, ln net.Listener, shutdownTimeout time.Duration) Service {
	if srv == nil {
		panic("service: http server must not be nil")
	}
	if ln == nil {
		panic("service: listener must not be nil")
	}
	return Func(func(ctx context.Context) error {
		var shutdownErr error
		stopDone := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(stopDone)
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				shutdownErr = errors.Join(err, srv.Close())
			}
		})

		err := srv.Serve(ln)
		if !stop() {
			<-stopDone
		}
		if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
			return shutdownErr
		}
		return errors.Join(err, shutdownErr)
	})
}

type entry struct {
	name string
	svc  Service
}

// Manager runs named [Service] instances together and implements [Service] so
// callers can nest managers.
type Manager struct {
	mu       sync.Mutex
	started  bool
	services []entry
}

// NewManager creates an empty [Manager].
func NewManager() *Manager { return &Manager{} }

// Add registers svc under name and panics if name is empty, svc is nil, or
// [Manager.Run] has already started.
func (m *Manager) Add(name string, svc Service) {
	if name == "" {
		panic("service: name must not be empty")
	}
	if fn, ok := svc.(Func); svc == nil || (ok && fn == nil) {
		panic("service: service must not be nil")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		panic("service: cannot add service after manager has started")
	}
	m.services = append(m.services, entry{name: name, svc: svc})
}

// AddFunc registers fn under name as a [Func] service.
func (m *Manager) AddFunc(name string, fn func(ctx context.Context) error) { m.Add(name, Func(fn)) }

// Run starts every registered service in its own goroutine, waits for all of
// them to exit, and returns all non-shutdown errors joined with [errors.Join].
// Run panics if called more than once and returns nil immediately when empty.
func (m *Manager) Run(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		panic("service: manager already started")
	}
	m.started = true
	m.mu.Unlock()
	if len(m.services) == 0 {
		return nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := scoped.Log(runCtx)

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error
	for _, e := range m.services {
		wg.Go(func() {
			log.Info("starting service", "service", e.name)
			err := e.svc.Run(runCtx)
			if err == nil || (errors.Is(err, context.Canceled) && (ctx.Err() != nil || runCtx.Err() != nil)) {
				log.Info("service stopped", "service", e.name)
				return
			}
			log.Error(err, "service failed", "service", e.name)
			errMu.Lock()
			errs = append(errs, fmt.Errorf("service %q: %w", e.name, err))
			errMu.Unlock()
			cancel()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
