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

package ao

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestGetContextSizeTool_Run(t *testing.T) {
	ctx := t.Context()

	t.Run("nil getter returns error", func(t *testing.T) {
		if _, err := NewGetContextSizeTool(nil).Run(ctx, nil); err == nil || !strings.Contains(err.Error(), "unavailable") {
			t.Fatalf("got err=%v, want unavailable error", err)
		}
	})

	t.Run("getter error propagated", func(t *testing.T) {
		tool := NewGetContextSizeTool(func(context.Context) (ContextSize, error) {
			return ContextSize{}, errors.New("boom")
		})
		if _, err := tool.Run(ctx, nil); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("got err=%v, want boom", err)
		}
	})

	t.Run("reports ceiling and percent used when ceiling is set", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			in      ContextSize
			wantPct int
		}{
			{"zero prompt tokens", ContextSize{RotationTokens: 200000}, 0},
			{"partial usage", ContextSize{PromptTokens: 150000, TotalPromptTokens: 320000, TotalCompletionTokens: 9000, RotationTokens: 200000}, 75},
			{"above ceiling", ContextSize{PromptTokens: 250000, TotalPromptTokens: 500000, TotalCompletionTokens: 12000, RotationTokens: 200000}, 125},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg, err := NewGetContextSizeTool(func(context.Context) (ContextSize, error) { return tc.in, nil }).Run(ctx, nil)
				if err != nil || msg.Role != "tool" || msg.Content == nil {
					t.Fatalf("Run got msg=%+v err=%v", msg, err)
				}
				var got ContextSize
				if err := json.Unmarshal([]byte(*msg.Content), &got); err != nil {
					t.Fatalf("unmarshal %q: %v", *msg.Content, err)
				}
				if got.PromptTokens != tc.in.PromptTokens || got.TotalPromptTokens != tc.in.TotalPromptTokens ||
					got.TotalCompletionTokens != tc.in.TotalCompletionTokens || got.RotationTokens != tc.in.RotationTokens {
					t.Errorf("got %+v, want tokens matching %+v", got, tc.in)
				}
				if got.PercentUsed == nil || *got.PercentUsed != tc.wantPct {
					t.Errorf("percent_used = %v, want %d", got.PercentUsed, tc.wantPct)
				}
			})
		}
	})

	t.Run("omits rotation fields when ceiling is unset", func(t *testing.T) {
		msg, err := NewGetContextSizeTool(func(context.Context) (ContextSize, error) {
			return ContextSize{PromptTokens: 12000, TotalPromptTokens: 25000, TotalCompletionTokens: 800}, nil
		}).Run(ctx, nil)
		if err != nil || msg.Content == nil {
			t.Fatalf("Run got msg=%+v err=%v", msg, err)
		}
		if strings.Contains(*msg.Content, "rotation_tokens") || strings.Contains(*msg.Content, "percent_used") {
			t.Errorf("expected rotation_tokens and percent_used omitted, got %s", *msg.Content)
		}
		var got ContextSize
		if err := json.Unmarshal([]byte(*msg.Content), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.PromptTokens != 12000 || got.TotalPromptTokens != 25000 || got.TotalCompletionTokens != 800 {
			t.Errorf("got %+v, want (12000, 25000, 800)", got)
		}
	})
}
