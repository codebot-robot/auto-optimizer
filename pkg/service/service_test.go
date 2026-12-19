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

package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func waitWorker(started chan<- struct{}, exited *atomic.Int32, onCancel func(context.Context) error) Func {
	return func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		err := onCancel(ctx)
		exited.Add(1)
		return err
	}
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, got none")
		}
	}()
	fn()
}

func TestManagerCleanShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, canceled, release := make(chan struct{}, 2), make(chan struct{}, 2), make(chan struct{})
	var drained atomic.Int32
	inner, outer := NewManager(), NewManager()
	inner.Add("nil", waitWorker(started, &drained, func(context.Context) error { canceled <- struct{}{}; <-release; return nil }))
	outer.Add("inner", inner)
	outer.Add("canceled", waitWorker(started, &drained, func(ctx context.Context) error { canceled <- struct{}{}; <-release; return ctx.Err() }))

	done := make(chan error, 1)
	go func() { done <- outer.Run(ctx) }()
	<-started
	<-started
	assertPanics(t, func() { outer.AddFunc("late", func(context.Context) error { return nil }) })
	cancel()
	<-canceled
	<-canceled
	select {
	case err := <-done:
		t.Fatalf("Run returned before drain: %v", err)
	default:
	}
	close(release)
	if err := <-done; err != nil || drained.Load() != 2 {
		t.Fatalf("Run() = %v (drained=%d), want nil (drained=2)", err, drained.Load())
	}
}

func TestManagerErrors(t *testing.T) {
	boom, drainErr := errors.New("boom"), errors.New("drain")
	for _, tc := range []struct {
		name, svcName   string
		failErr, sibErr error
		nested          bool
	}{
		{"cancels sibling", "failing", boom, nil, false},
		{"unexpected canceled", "unexpected-cancel", context.Canceled, nil, false},
		{"joins drain error", "failing", boom, drainErr, false},
		{"nested error", "inner-fail", boom, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			var exited atomic.Int32
			onCancel := context.Context.Err
			if tc.sibErr != nil {
				onCancel = func(context.Context) error { return tc.sibErr }
			}
			sib := waitWorker(started, &exited, onCancel)
			outer := NewManager()
			outer.Add("sibling", sib)
			target, wantSibs := outer, int32(1)
			if tc.nested {
				wantSibs, target = 2, NewManager()
				target.Add("inner-sibling", sib)
				outer.Add("inner", target)
			}
			target.AddFunc(tc.svcName, func(context.Context) error {
				for range wantSibs {
					<-started
				}
				return tc.failErr
			})

			err := outer.Run(t.Context())
			if !errors.Is(err, tc.failErr) || !strings.Contains(err.Error(), tc.svcName) ||
				(tc.nested && !strings.Contains(err.Error(), "inner")) ||
				(tc.sibErr != nil && (!errors.Is(err, tc.sibErr) || !strings.Contains(err.Error(), "sibling"))) ||
				exited.Load() != wantSibs {
				t.Fatalf("Run() = %v (exited=%d), want %v/%v (exited=%d)", err, exited.Load(), tc.failErr, tc.sibErr, wantSibs)
			}
		})
	}
}

func TestManagerPanics(t *testing.T) {
	noop := func(context.Context) error { return nil }
	ran := NewManager()
	if err := ran.Run(t.Context()); err != nil {
		t.Fatalf("empty Run() = %v, want nil", err)
	}
	for _, fn := range []func(){
		func() { NewManager().Add("", Func(noop)) },
		func() { NewManager().Add("svc", nil) },
		func() { NewManager().Add("svc", Func(nil)) },
		func() { NewManager().AddFunc("", noop) },
		func() { NewManager().AddFunc("svc", nil) },
		func() { ran.Add("late", Func(noop)) },
		func() { _ = ran.Run(t.Context()) },
	} {
		assertPanics(t, fn)
	}
}
