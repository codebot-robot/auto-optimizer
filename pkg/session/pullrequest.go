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

package session

import "errors"

// ErrPullRequestRequested reports that a tool asked the control plane to review
// and push the session's commits as a pull request. The session loop appends
// the tool response and returns this sentinel to stop the current turn instead
// of retrying or reporting a tool failure.
var ErrPullRequestRequested = errors.New("pull request requested")
