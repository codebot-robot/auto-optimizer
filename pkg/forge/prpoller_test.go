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

package forge

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingPRForge struct {
	*FakeForge
	listCalls atomic.Int32
	mu        sync.Mutex
	checkSHAs []string
}

func (c *countingPRForge) ListPullRequests(ctx context.Context, repoURL, headPrefix string) ([]PullRequest, error) {
	c.listCalls.Add(1)
	return c.FakeForge.ListPullRequests(ctx, repoURL, headPrefix)
}

func (c *countingPRForge) ListCheckRuns(ctx context.Context, repoURL, commitSHA string) ([]CheckRun, error) {
	c.mu.Lock()
	c.checkSHAs = append(c.checkSHAs, commitSHA)
	c.mu.Unlock()
	return c.FakeForge.ListCheckRuns(ctx, repoURL, commitSHA)
}

func (c *countingPRForge) takeCheckSHAs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.checkSHAs
	c.checkSHAs = nil
	return out
}

func TestPRPoller_SharedPollingAndVersionChange(t *testing.T) {
	const (
		repoA = "https://github.com/gke-labs/repo-a"
		repoB = "https://github.com/gke-labs/repo-b"
	)
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	now := t0

	fake := &countingPRForge{FakeForge: NewFake()}
	fake.SetPullRequests(repoA, []PullRequest{
		{Number: 1, State: "open", HeadSHA: "aaa", UpdatedAt: t0},
		{Number: 2, State: "open", HeadSHA: "bbb", UpdatedAt: t0},
	})
	fake.SetPullRequests(repoB, []PullRequest{
		{Number: 9, State: "open", HeadSHA: "ccc", UpdatedAt: t0},
	})

	poller := NewPRPoller(PRPollerOptions{
		ForgeFor:     func(string) (Forge, error) { return fake, nil },
		PollInterval: 30 * time.Second,
		Clock:        func() time.Time { return now },
	})

	// No watched repos -> PollOnce does not call forge.
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("PollOnce (empty): %v", err)
	}
	if fake.listCalls.Load() != 0 {
		t.Fatalf("listCalls = %d, want 0 when no repos are watched", fake.listCalls.Load())
	}

	// Watching multiple PRs in repoA polls repoA only once and ignores unwatched repoB.
	poller.Watch(repoA, 1)
	poller.Watch(repoA, 2)
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if fake.listCalls.Load() != 1 {
		t.Fatalf("listCalls = %d, want 1 for shared repoA poll", fake.listCalls.Load())
	}
	if _, ok := poller.Get(repoB, 9); ok {
		t.Errorf("unwatched repoB should not be cached")
	}

	snap1, ok := poller.Get(repoA, 1)
	if !ok || snap1.Version == "" || !snap1.ObservedAt.Equal(t0) {
		t.Fatalf("Get(repoA, 1) = (%+v, %v), want cached snapshot at t0", snap1, ok)
	}
	snap2, ok := poller.Get(repoA, 2)
	if !ok || snap2.Version == "" {
		t.Fatalf("Get(repoA, 2) = (%+v, %v), want cached snapshot", snap2, ok)
	}

	// Polling again with unchanged data produces identical Version tokens.
	now = t0.Add(time.Minute)
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	again1, _ := poller.Get(repoA, 1)
	if again1.Version != snap1.Version {
		t.Errorf("unchanged PR version changed: %q -> %q", snap1.Version, again1.Version)
	}

	// New commit (HeadSHA) or comment (UpdatedAt) or state change updates Version.
	fake.SetPullRequests(repoA, []PullRequest{
		{Number: 1, State: "open", HeadSHA: "aaa2", UpdatedAt: t0},
		{Number: 2, State: "open", HeadSHA: "bbb", UpdatedAt: t0.Add(time.Minute)},
	})
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("third PollOnce: %v", err)
	}
	upd1, _ := poller.Get(repoA, 1)
	upd2, _ := poller.Get(repoA, 2)
	if upd1.Version == snap1.Version {
		t.Errorf("expected version change for HeadSHA update")
	}
	if upd2.Version == snap2.Version {
		t.Errorf("expected version change for UpdatedAt update")
	}

	// Merged transition changes Version even when State and UpdatedAt are unchanged.
	closedV := PullRequestVersion(PullRequest{Number: 1, State: "closed", Merged: false, HeadSHA: "aaa2", UpdatedAt: t0})
	mergedV := PullRequestVersion(PullRequest{Number: 1, State: "closed", Merged: true, HeadSHA: "aaa2", UpdatedAt: t0})
	if closedV == mergedV {
		t.Errorf("expected version change between closed-unmerged and merged PRs")
	}
}

func TestPRPoller_TransientErrorsPreserveCache(t *testing.T) {
	const (
		repoA = "https://github.com/gke-labs/repo-a"
		repoB = "https://github.com/gke-labs/repo-b"
	)
	fake := NewFake()
	fake.SetPullRequests(repoA, []PullRequest{{Number: 42, State: "open", HeadSHA: "sha1"}})
	fake.SetPullRequests(repoB, []PullRequest{{Number: 7, State: "open", HeadSHA: "sha2"}})

	var failRepoA error
	poller := NewPRPoller(PRPollerOptions{
		ForgeFor: func(repoURL string) (Forge, error) {
			if repoURL == repoA && failRepoA != nil {
				return nil, failRepoA
			}
			return fake, nil
		},
	})
	poller.Watch(repoA, 42)
	poller.Watch(repoB, 7)

	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("initial PollOnce: %v", err)
	}
	initialA, ok := poller.Get(repoA, 42)
	if !ok {
		t.Fatal("expected initial snapshot for repoA PR #42")
	}

	// Forge lookup error on repoA preserves repoA cache while still refreshing repoB.
	failRepoA = errors.New("forge unavailable")
	fake.SetPullRequests(repoB, []PullRequest{{Number: 7, State: "closed", HeadSHA: "sha2"}})
	if err := poller.PollOnce(t.Context()); err == nil {
		t.Fatal("expected error from PollOnce when repoA forge lookup fails")
	}
	stillA, ok := poller.Get(repoA, 42)
	if !ok || stillA.Version != initialA.Version {
		t.Errorf("repoA cache after forge error = (%+v, %v), want preserved %+v", stillA, ok, initialA)
	}
	snapB, ok := poller.Get(repoB, 7)
	if !ok || snapB.PullRequest.State != "closed" {
		t.Errorf("repoB after repoA error = (%+v, %v), want closed", snapB, ok)
	}

	// ListPullRequests error also preserves existing cache until recovery.
	failRepoA = nil
	fake.SetListPullRequestsError(errors.New("github 502"))
	if err := poller.PollOnce(t.Context()); err == nil {
		t.Fatal("expected error from PollOnce on ListPullRequests failure")
	}
	stillA, ok = poller.Get(repoA, 42)
	if !ok || stillA.Version != initialA.Version {
		t.Errorf("repoA cache after list error = (%+v, %v), want preserved %+v", stillA, ok, initialA)
	}

	// Recovery updates the cache.
	fake.SetPullRequests(repoA, []PullRequest{{Number: 42, State: "closed", HeadSHA: "sha1"}})
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("recovery PollOnce: %v", err)
	}
	recoveredA, _ := poller.Get(repoA, 42)
	if recoveredA.PullRequest.State != "closed" || recoveredA.Version == initialA.Version {
		t.Errorf("recovered repoA = %+v, want closed with new version", recoveredA)
	}
}

func TestPRPoller_RunPollsNewlyWatchedRepoAndStopsOnCancel(t *testing.T) {
	const repoURL = "https://github.com/gke-labs/repo-run"
	fake := NewFake()
	fake.SetPullRequests(repoURL, []PullRequest{{Number: 5, State: "open"}})

	poller := NewPRPoller(PRPollerOptions{
		ForgeFor:     func(string) (Forge, error) { return fake, nil },
		PollInterval: time.Hour,
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- poller.Run(ctx)
	}()

	poller.Watch(repoURL, 5)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := poller.Get(repoURL, 5); ok && snap.PullRequest.State == "open" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := poller.Get(repoURL, 5); !ok {
		cancel()
		t.Fatal("Run did not populate cache for newly watched repo")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run exit error = %v, want context.Canceled", err)
	}
}

func TestPRPoller_Subscribe(t *testing.T) {
	const repoURL = "https://github.com/gke-labs/repo-sub"
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	now := t0

	fake := NewFake()
	fake.SetPullRequests(repoURL, []PullRequest{
		{Number: 1, State: "open", HeadSHA: "aaa", UpdatedAt: t0},
		{Number: 2, State: "open", HeadSHA: "bbb", UpdatedAt: t0},
	})
	poller := NewPRPoller(PRPollerOptions{
		ForgeFor: func(string) (Forge, error) { return fake, nil },
		Clock:    func() time.Time { return now },
	})

	type event struct {
		repo    string
		number  int
		version string
	}
	var events []event
	poller.Subscribe(nil)
	poller.Subscribe(func(repo string, number int, snap PRSnapshot) {
		// Calling Get and Watch from a listener must not deadlock and must see the cached snapshot.
		got, ok := poller.Get(repo, number)
		if !ok || got.Version != snap.Version {
			t.Errorf("Get(%s, %d) inside listener = (%+v, %v), want version %q", repo, number, got, ok, snap.Version)
		}
		poller.Watch(repo, 99)
		events = append(events, event{repo: repo, number: number, version: snap.Version})
	})

	// Initial cache population fires for each cached PR.
	poller.Watch(repoURL, 1)
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("initial PollOnce: %v", err)
	}
	if len(events) != 2 || events[0].number != 1 || events[1].number != 2 {
		t.Fatalf("initial events = %+v, want PRs 1 and 2", events)
	}
	v1 := events[0].version

	// Unchanged versions stay silent even as the clock advances.
	events = nil
	now = t0.Add(time.Minute)
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("unchanged PollOnce: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("events on unchanged poll = %+v, want none", events)
	}

	// Updating PR #1 and adding PR #3 notifies only #1 and #3.
	fake.SetPullRequests(repoURL, []PullRequest{
		{Number: 1, State: "open", HeadSHA: "aaa2", UpdatedAt: t0},
		{Number: 2, State: "open", HeadSHA: "bbb", UpdatedAt: t0},
		{Number: 3, State: "open", HeadSHA: "ccc", UpdatedAt: t0},
	})
	if err := poller.PollOnce(t.Context()); err != nil {
		t.Fatalf("updated PollOnce: %v", err)
	}
	if len(events) != 2 || events[0].number != 1 || events[0].version == v1 || events[1].number != 3 {
		t.Fatalf("updated events = %+v, want PR #1 (new version) and PR #3", events)
	}
}

func TestPRPoller_CheckRuns(t *testing.T) {
	const repoURL = "https://github.com/gke-labs/repo-checks"
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	now := t0

	fake := &countingPRForge{FakeForge: NewFake()}
	prs := []PullRequest{
		{Number: 1, State: "open", HeadSHA: "sha-watched-open", UpdatedAt: t0},
		{Number: 2, State: "open", HeadSHA: "sha-unwatched-open", UpdatedAt: t0},
		{Number: 3, State: "closed", Merged: false, HeadSHA: "sha-watched-closed", UpdatedAt: t0},
		{Number: 4, State: "closed", Merged: true, HeadSHA: "sha-watched-merged", UpdatedAt: t0},
		{Number: 5, State: "open", HeadSHA: "", UpdatedAt: t0},
	}
	fake.SetPullRequests(repoURL, prs)
	fake.SetPullRequestChecks(repoURL, 1, []CheckRun{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "in_progress"},
	})

	poller := NewPRPoller(PRPollerOptions{
		ForgeFor: func(string) (Forge, error) { return fake, nil },
		Clock:    func() time.Time { return now },
	})
	poller.Watch(repoURL, 1)
	poller.Watch(repoURL, 3)
	poller.Watch(repoURL, 4)
	poller.Watch(repoURL, 5)

	var woke []int
	poller.Subscribe(func(_ string, number int, _ PRSnapshot) {
		woke = append(woke, number)
	})
	poll := func(label string) []string {
		t.Helper()
		woke = nil
		if err := poller.PollOnce(t.Context()); err != nil {
			t.Fatalf("%s PollOnce: %v", label, err)
		}
		return fake.takeCheckSHAs()
	}

	// Only watched open PR #1 with non-empty HeadSHA fetches check runs.
	if shas := poll("initial"); !slices.Equal(shas, []string{"sha-watched-open"}) {
		t.Fatalf("check run SHAs = %v, want [sha-watched-open]", shas)
	}
	snap1, _ := poller.Get(repoURL, 1)

	// Reordered identical check runs keep Version deterministic and silent.
	fake.SetPullRequestChecks(repoURL, 1, []CheckRun{
		{Name: "lint", Status: "in_progress"},
		{Name: "unit", Status: "completed", Conclusion: "success"},
	})
	poll("reordered")
	if len(woke) != 0 {
		t.Fatalf("expected no wakeups for reordered identical checks, got %v", woke)
	}

	// Check run completion with failure wakes listeners with unchanged UpdatedAt.
	fake.SetPullRequestChecks(repoURL, 1, []CheckRun{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "failure"},
	})
	poll("failure")
	snapFail, _ := poller.Get(repoURL, 1)
	if snapFail.Version == snap1.Version || !slices.Equal(woke, []int{1}) {
		t.Fatalf("after failure: version changed=%v woke=%v, want changed and [1]", snapFail.Version != snap1.Version, woke)
	}

	// Gaining check-run annotations changes Version and wakes listeners with unchanged UpdatedAt.
	fake.SetPullRequestChecks(repoURL, 1, []CheckRun{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "success", AnnotationCount: 2},
	})
	poll("annotations")
	snapAnn, _ := poller.Get(repoURL, 1)
	if snapAnn.Version == snapFail.Version || !slices.Equal(woke, []int{1}) {
		t.Fatalf("after annotations: version changed=%v woke=%v, want changed and [1]", snapAnn.Version != snapFail.Version, woke)
	}

	// Transient check-run error does not break polling, overwrite PR #1's cache, or wake PR #1.
	now = t0.Add(time.Minute)
	prs[1].Title = "Updated unwatched PR"
	fake.SetPullRequests(repoURL, prs)
	fake.SetListCheckRunsError(errors.New("github 502"))
	poll("transient check error")
	stillAnn, _ := poller.Get(repoURL, 1)
	if stillAnn.Version != snapAnn.Version || !stillAnn.ObservedAt.Equal(snapAnn.ObservedAt) {
		t.Errorf("PR #1 cache after check error = %+v, want preserved %+v", stillAnn, snapAnn)
	}
	if !slices.Equal(woke, []int{2}) {
		t.Errorf("woke after transient check error = %v, want [2] only", woke)
	}

	// Rate-limit floor stops remaining check-run fetches in the sweep and preserves caches.
	poller.Watch(repoURL, 2)
	fake.SetPullRequestChecks(repoURL, 2, []CheckRun{{Name: "unit", Status: "completed", Conclusion: "success"}})
	poll("watch PR #2")
	snap2, _ := poller.Get(repoURL, 2)

	fake.SetListCheckRunsError(&RateLimitFloorError{Remaining: 50, Floor: 100})
	if shas := poll("rate limit floor"); len(shas) != 1 {
		t.Fatalf("rate-limited sweep fetched %d SHAs (%v), want 1", len(shas), shas)
	}
	if len(woke) != 0 {
		t.Errorf("woke after rate limit floor = %v, want none", woke)
	}
	if got1, _ := poller.Get(repoURL, 1); got1.Version != snapAnn.Version {
		t.Errorf("PR #1 version changed on rate limit: %q -> %q", snapAnn.Version, got1.Version)
	}
	if got2, _ := poller.Get(repoURL, 2); got2.Version != snap2.Version {
		t.Errorf("PR #2 version changed on rate limit: %q -> %q", snap2.Version, got2.Version)
	}
}
