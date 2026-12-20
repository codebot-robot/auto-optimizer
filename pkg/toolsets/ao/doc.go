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

// Package ao provides control-plane tools for auto-optimizer sessions.
//
// Sessions call these tools to coordinate with the control plane. Pull request
// tools open, inspect, list, update, and comment on pull requests in the
// session's repository. Session tools launch and list sessions in the same run,
// exchange messages, inspect context token usage, wait for events without
// spending model turns, and finish a session with a summary.
package ao
