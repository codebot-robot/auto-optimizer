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

package web

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"
	"sync"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/run"
	"github.com/gke-labs/auto-optimizer/pkg/state"
)

// GoalPageData contains data for rendering the goal detail page.
type GoalPageData struct {
	// Repo holds the repository record that owns the goal.
	Repo *state.Repo
	// Record holds the synced goal metadata and definition.
	Record *state.GoalRecord
	// ScheduleStatus holds the scheduler's latest decision for the goal when available.
	ScheduleStatus *run.GoalScheduleStatus
	// Runs lists runs for the goal in display order.
	Runs []*state.Run
	// User holds the signed-in user login for the layout header.
	User string
}

// RunStartTime returns the run's pending timestamp, falling back to the timestamp encoded in its ID.
func (GoalPageData) RunStartTime(r *state.Run) time.Time {
	return runStartTime(r)
}

// Title returns the repository key and goal name for the layout header.
// It returns only the goal name when Repo is nil, or "Goal" when the goal name
// is unset.
func (d GoalPageData) Title() string {
	if d.Record != nil && d.Record.Goal != nil && d.Record.Goal.Name != "" {
		if d.Repo != nil {
			return d.Repo.Key().String() + "/" + d.Record.Goal.Name
		}
		return d.Record.Goal.Name
	}
	return "Goal"
}

// InFlight returns false because the goal page does not auto-refresh.
func (GoalPageData) InFlight() bool {
	return false
}

//go:embed goal_page.html
var goalPageHTML string

var goalPageTmpl = sync.OnceValue(func() *template.Template {
	return parsePageTemplate(goalPageHTML)
})

// RenderGoalPage renders the goal detail page.
func RenderGoalPage(ctx context.Context, w http.ResponseWriter, data GoalPageData) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	populateUser(ctx, &data.User)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return goalPageTmpl().Execute(w, data)
}
