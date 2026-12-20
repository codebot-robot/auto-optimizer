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

// GoalEntry pairs a goal record with its most recent run and scheduler status.
type GoalEntry struct {
	// Record holds the synced goal metadata.
	Record *state.GoalRecord
	// LatestRun holds the most recent run for the goal when one exists.
	LatestRun *state.Run
	// ScheduleStatus holds the scheduler's latest decision for the goal when available.
	ScheduleStatus *run.GoalScheduleStatus
}

// RepoPageData contains data for rendering the repository detail page.
type RepoPageData struct {
	// Repo holds the repository record for this page.
	Repo *state.Repo
	// Goals lists the goals configured in Repo with their latest runs and scheduler status.
	Goals []GoalEntry
	// RecentRuns lists recent runs for Repo in display order.
	RecentRuns []*state.Run
	// ActionError holds the error message when starting a run fails.
	ActionError string
	// User holds the signed-in user login for the layout header.
	User string
}

// RunStartTime returns the run's pending timestamp, falling back to the timestamp encoded in its ID.
func (RepoPageData) RunStartTime(r *state.Run) time.Time {
	return runStartTime(r)
}

func runStartTime(r *state.Run) time.Time {
	if r == nil {
		return time.Time{}
	}
	if t, ok := r.PhaseTimestamps[state.PhasePending]; ok && !t.IsZero() {
		return t
	}
	t, err := state.ParseRunIDTime(r.ID)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Title returns the repository key for the layout header, or "Repository" when
// Repo is nil.
func (d RepoPageData) Title() string {
	if d.Repo != nil {
		return d.Repo.Key().String()
	}
	return "Repository"
}

// InFlight returns false because the repository page does not auto-refresh.
func (RepoPageData) InFlight() bool {
	return false
}

//go:embed repo_page.html
var repoPageHTML string

var repoPageTmpl = sync.OnceValue(func() *template.Template {
	return parsePageTemplate(repoPageHTML)
})

// RenderRepoPage renders the repository detail page.
func RenderRepoPage(ctx context.Context, w http.ResponseWriter, data RepoPageData) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	populateUser(ctx, &data.User)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	return repoPageTmpl().Execute(w, data)
}
