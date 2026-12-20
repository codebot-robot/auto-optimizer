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
	"fmt"

	"github.com/gke-labs/auto-optimizer/pkg/llm"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

var _ tools.Tool = &GetContextSizeTool{}

// ContextSize reports a session's latest prompt token count, cumulative token
// usage, and configured rotation ceiling.
type ContextSize struct {
	PromptTokens          int64 `json:"prompt_tokens"`
	TotalPromptTokens     int64 `json:"total_prompt_tokens"`
	TotalCompletionTokens int64 `json:"total_completion_tokens"`
	RotationTokens        int64 `json:"rotation_tokens,omitempty"`
	PercentUsed           *int  `json:"percent_used,omitempty"`
}

// ContextSizeGetter returns the calling session's token usage and rotation ceiling.
type ContextSizeGetter func(ctx context.Context) (ContextSize, error)

// GetContextSizeTool reports the calling session's current context size and
// configured rotation ceiling.
type GetContextSizeTool struct {
	getter ContextSizeGetter
}

// NewGetContextSizeTool returns a new GetContextSizeTool instance.
func NewGetContextSizeTool(getter ContextSizeGetter) *GetContextSizeTool {
	return &GetContextSizeTool{getter: getter}
}

// Schema implements tools.Tool.
func (t *GetContextSizeTool) Schema() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name: "get_context_size",
			Description: "Return the current session's latest prompt token count, cumulative prompt and completion tokens, " +
				"and the configured rotation token ceiling with percent used when set.",
			Parameters: map[string]any{
				"type": "object",
			},
		},
	}
}

// Run implements tools.Tool.
func (t *GetContextSizeTool) Run(ctx context.Context, _ tools.Sandbox) (llm.Message, error) {
	if t.getter == nil {
		return llm.Message{}, errors.New("cannot call get_context_size: context size is unavailable")
	}
	info, err := t.getter(ctx)
	if err != nil {
		return llm.Message{}, err
	}
	if info.RotationTokens > 0 && info.PercentUsed == nil {
		pct := 0
		if info.PromptTokens > 0 {
			pct = int(info.PromptTokens * 100 / info.RotationTokens)
		}
		info.PercentUsed = &pct
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return llm.Message{}, fmt.Errorf("marshalling context size: %w", err)
	}
	content := string(data)
	return llm.Message{
		Role:    "tool",
		Content: &content,
	}, nil
}
