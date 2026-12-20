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

package reconcile

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var podKey = client.ObjectKey{Namespace: "default", Name: "p1"}

func newCountingClient(phase corev1.PodPhase, hooks interceptor.Funcs) (client.Client, *atomic.Int32) {
	var updates atomic.Int32
	orig := hooks.SubResourceUpdate
	hooks.SubResourceUpdate = func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		updates.Add(1)
		if orig != nil {
			return orig(ctx, c, sub, obj, opts...)
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}, Status: corev1.PodStatus{Phase: phase}}
	return fake.NewClientBuilder().WithStatusSubresource(&corev1.Pod{}).WithObjects(pod).WithInterceptorFuncs(hooks).Build(), &updates
}

func getPod(t *testing.T, c client.Client) corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	if err := c.Get(t.Context(), podKey, &pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestStatusOpCoalesceMidFlushAndSkipUnchanged(t *testing.T) {
	ctx := t.Context()
	c, updates := newCountingClient(corev1.PodPending, interceptor.Funcs{})
	pod := getPod(t, c)

	var beforeWrites int
	op := NewStatusOp(c, &pod).WithBeforeWrite(func(p *corev1.Pod) {
		beforeWrites++
		now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
		p.Status.StartTime = &now
	})

	op.Mutate(func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending })
	if updated, err := op.Flush(ctx); err != nil || updated || updates.Load() != 0 || beforeWrites != 0 {
		t.Fatalf("unchanged flush: updated=%v err=%v updates=%d beforeWrites=%d", updated, err, updates.Load(), beforeWrites)
	}

	op.Mutate(func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning })
	if updated, err := op.Flush(ctx); err != nil || !updated || updates.Load() != 1 {
		t.Fatalf("mid-reconcile flush: updated=%v err=%v updates=%d", updated, err, updates.Load())
	}

	op.Mutate(func(p *corev1.Pod) { p.Status.Reason = "Done" })
	op.Mutate(func(p *corev1.Pod) { p.Status.Message = "finished" })
	if updates.Load() != 1 {
		t.Fatalf("expected no write before flush, got %d", updates.Load())
	}
	if updated, err := op.Flush(ctx); err != nil || !updated || updates.Load() != 2 {
		t.Fatalf("final flush: updated=%v err=%v updates=%d", updated, err, updates.Load())
	}
	if updated, err := op.Flush(ctx); err != nil || updated || updates.Load() != 2 {
		t.Fatalf("repeat flush should skip: updated=%v err=%v updates=%d", updated, err, updates.Load())
	}
	if stored := getPod(t, c); stored.Status.Phase != corev1.PodRunning || stored.Status.Reason != "Done" || stored.Status.Message != "finished" || stored.Status.StartTime == nil {
		t.Fatalf("unexpected persisted status: %+v", stored.Status)
	}
}

func TestStatusOpConflictRetryAndGuard(t *testing.T) {
	ctx := t.Context()
	c, updates := newCountingClient(corev1.PodRunning, interceptor.Funcs{})
	stale, concurrent := getPod(t, c), getPod(t, c)
	concurrent.Status.HostIP = "10.0.0.1"
	if err := c.Status().Update(ctx, &concurrent); err != nil {
		t.Fatal(err)
	}
	updates.Store(0)

	notDone := func(p *corev1.Pod) bool { return p.Status.Phase != corev1.PodSucceeded }
	op := NewStatusOp(c, &stale).WithGuard(notDone)
	op.Mutate(func(p *corev1.Pod) { p.Status.Message = "retried" })
	if updated, err := op.Flush(ctx); err != nil || !updated || updates.Load() != 2 || stale.Status.HostIP != "10.0.0.1" || stale.Status.Message != "retried" {
		t.Fatalf("conflict retry: updated=%v err=%v updates=%d status=%+v", updated, err, updates.Load(), stale.Status)
	}

	stale2, concurrent := getPod(t, c), getPod(t, c)
	concurrent.Status.Phase = corev1.PodSucceeded
	if err := c.Status().Update(ctx, &concurrent); err != nil {
		t.Fatal(err)
	}

	noRetry := NewStatusOp(c, stale2.DeepCopy()).WithoutConflictRetry()
	noRetry.Mutate(func(p *corev1.Pod) { p.Status.Message = "stale" })
	if _, err := noRetry.Flush(ctx); !k8serrors.IsConflict(err) {
		t.Fatalf("expected conflict without retry, got %v", err)
	}

	guarded := NewStatusOp(c, &stale2).WithGuard(notDone)
	guarded.Mutate(func(p *corev1.Pod) { p.Status.Message = "skip" })
	if updated, err := guarded.Flush(ctx); err != nil || updated || stale2.Status.Phase != corev1.PodSucceeded || stale2.Status.Message == "skip" {
		t.Fatalf("guarded conflict skip: updated=%v err=%v status=%+v", updated, err, stale2.Status)
	}
}

func TestUpdateStatusCheckpointConflictAndDetachedTimeout(t *testing.T) {
	c, updates := newCountingClient(corev1.PodRunning, interceptor.Funcs{})
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}

	if err := UpdateStatus(t.Context(), c, target, func(*corev1.Pod) bool { return false }); err != nil || updates.Load() != 0 {
		t.Fatalf("precondition skip: err=%v updates=%d", err, updates.Load())
	}

	// Simulate a concurrent write on the first attempt to exercise conflict retry.
	var injected bool
	if err := UpdateStatus(t.Context(), c, target, func(p *corev1.Pod) bool {
		if !injected {
			injected = true
			other := getPod(t, c)
			other.Status.HostIP = "10.0.0.2"
			if err := c.Status().Update(t.Context(), &other); err != nil {
				t.Fatal(err)
			}
		}
		p.Status.Reason = "Checkpointed"
		return true
	}); err != nil || target.Status.HostIP != "10.0.0.2" || target.Status.Reason != "Checkpointed" {
		t.Fatalf("UpdateStatus conflict retry: err=%v status=%+v", err, target.Status)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := UpdateStatus(canceledCtx, c, target, func(p *corev1.Pod) bool {
		p.Status.Message = "canceled"
		return true
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected Canceled on UpdateStatus, got %v", err)
	}
	if err := UpdateStatusDetached(canceledCtx, c, target, time.Second, func(p *corev1.Pod) bool {
		p.Status.Message = "detached"
		return true
	}); err != nil || target.Status.Message != "detached" {
		t.Fatalf("UpdateStatusDetached on canceled ctx: err=%v status=%+v", err, target.Status)
	}

	slowClient, _ := newCountingClient(corev1.PodRunning, interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err := UpdateStatusDetached(canceledCtx, slowClient, target, 20*time.Millisecond, func(p *corev1.Pod) bool {
		p.Status.Message = "late"
		return true
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}
