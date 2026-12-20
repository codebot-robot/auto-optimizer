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

// Package reconcile provides Kubernetes status-update helpers for immediate
// checkpoints and deferred per-reconcile flushes.
package reconcile

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultDetachedTimeout bounds UpdateStatusDetached when timeout <= 0.
const DefaultDetachedTimeout = 10 * time.Second

// UpdateStatus fetches obj from c, applies mutate, and updates the status
// subresource when mutate returns true and obj changed. It retries on
// optimistic concurrency conflicts and skips the write when mutate returns false.
func UpdateStatus[T client.Object](ctx context.Context, c client.Client, obj T, mutate func(T) bool) error {
	if mutate == nil {
		return nil
	}
	key := client.ObjectKeyFromObject(obj)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.Get(ctx, key, obj); err != nil {
			return err
		}
		before := obj.DeepCopyObject()
		if !mutate(obj) || equality.Semantic.DeepEqual(before, obj) {
			return nil
		}
		return c.Status().Update(ctx, obj)
	})
}

// UpdateStatusDetached runs UpdateStatus with a context detached from caller
// cancellation and bounded by timeout.
func UpdateStatusDetached[T client.Object](ctx context.Context, c client.Client, obj T, timeout time.Duration, mutate func(T) bool) error {
	if timeout <= 0 {
		timeout = DefaultDetachedTimeout
	}
	detachedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return UpdateStatus(detachedCtx, c, obj, mutate)
}

// StatusOp accumulates best-effort status mutations during a reconcile and
// persists them in a single Status().Update call on Flush.
type StatusOp[T client.Object] struct {
	client          client.Client
	obj             T
	persisted       T
	mutations       []func(T)
	guard           func(T) bool
	beforeWrite     func(T)
	noConflictRetry bool
}

// NewStatusOp creates a StatusOp tracking status changes relative to obj.
func NewStatusOp[T client.Object](c client.Client, obj T) *StatusOp[T] {
	return &StatusOp[T]{client: c, obj: obj, persisted: obj.DeepCopyObject().(T)}
}

// Object returns the working object tracked by op.
func (op *StatusOp[T]) Object() T { return op.obj }

// WithGuard sets a precondition checked against the last persisted object
// before mutating or writing status.
func (op *StatusOp[T]) WithGuard(fn func(T) bool) *StatusOp[T] { op.guard = fn; return op }

// WithBeforeWrite sets a hook run right before Status().Update only after op
// confirms that status changed, such as bumping ObservedAt.
func (op *StatusOp[T]) WithBeforeWrite(fn func(T)) *StatusOp[T] { op.beforeWrite = fn; return op }

// WithoutConflictRetry disables conflict retries on Flush so stale objects
// return Kubernetes conflict errors directly.
func (op *StatusOp[T]) WithoutConflictRetry() *StatusOp[T] { op.noConflictRetry = true; return op }

// Mutate applies fn to the working object and records it for replay on conflict.
func (op *StatusOp[T]) Mutate(fn func(T)) {
	if fn == nil || (op.guard != nil && !op.guard(op.persisted)) {
		return
	}
	fn(op.obj)
	op.mutations = append(op.mutations, fn)
}

// Flush writes pending status changes in one Status().Update call. It returns
// true if it wrote an update and false when status was unchanged or the guard
// rejected the write.
func (op *StatusOp[T]) Flush(ctx context.Context) (bool, error) {
	if equality.Semantic.DeepEqual(op.persisted, op.obj) || (op.guard != nil && !op.guard(op.persisted)) {
		op.mutations = nil
		return false, nil
	}
	key := client.ObjectKeyFromObject(op.obj)
	attempt, updated := 0, false
	shouldRetry := func(err error) bool {
		return !op.noConflictRetry && len(op.mutations) > 0 && k8serrors.IsConflict(err)
	}
	err := retry.OnError(retry.DefaultRetry, shouldRetry, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			if err := op.client.Get(ctx, key, op.obj); err != nil {
				return err
			}
			before := op.obj.DeepCopyObject().(T)
			if op.guard != nil && !op.guard(op.obj) {
				op.persisted, op.mutations = before, nil
				return nil
			}
			for _, fn := range op.mutations {
				fn(op.obj)
			}
			if equality.Semantic.DeepEqual(before, op.obj) {
				op.persisted, op.mutations = before, nil
				return nil
			}
		}
		attempt++
		if op.beforeWrite != nil {
			op.beforeWrite(op.obj)
		}
		if err := op.client.Status().Update(ctx, op.obj); err != nil {
			return err
		}
		op.persisted, op.mutations, updated = op.obj.DeepCopyObject().(T), nil, true
		return nil
	})
	return updated, err
}
