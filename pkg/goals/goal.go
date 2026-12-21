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

// Package goals loads, parses, and validates repository goal definitions from
// Markdown files.
//
// Each goal file holds Markdown instructions for the agent and may begin with
// optional YAML front matter delimited by "---" lines.
// Front matter configures machine-readable settings such as metric commands,
// verification commands, budgets, and schedules.
package goals

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// Kind identifies whether a goal uses automated metric measurements or
// maintainer judgment.
type Kind string

const (
	// KindMetric marks a goal that defines a [Metric] section for automated
	// benchmark measurement.
	KindMetric Kind = "metric"

	// KindJudged marks a goal without a [Metric] section.
	// Maintainers evaluate pull requests for judged goals without automated
	// metric scoring.
	KindJudged Kind = "judged"
)

// Goal holds a parsed and validated goal definition from a Markdown file.
type Goal struct {
	// Name uniquely identifies the goal within a repository.
	// [LoadDir] derives Name from the Markdown filename by stripping the .md
	// suffix.
	// [Parse] validates that Name is safe for use in a git branch name.
	Name string `json:"name"`

	// Body holds the Markdown instructions that follow any optional YAML front
	// matter.
	// The control plane passes Body to the coding agent as the goal prompt.
	Body string `json:"body"`

	// Hash holds the hex-encoded SHA-256 digest of the raw goal file bytes.
	// The scheduler compares Hash against previous runs to detect goal edits.
	Hash string `json:"hash"`

	// Metric defines benchmark parameters for a [KindMetric] goal.
	// Metric is nil for [KindJudged] goals.
	Metric *Metric `json:"metric,omitempty"`

	// Verify holds an optional shell command that checks candidate changes in
	// the sandbox.
	// The harness runs this command before pushing or opening or updating a pull
	// request and requires exit status 0.
	Verify string `json:"verify,omitempty"`

	// Budget specifies optional duration and cost limits for a run of this goal.
	Budget *Budget `json:"budget,omitempty"`

	// Schedule controls when the scheduler starts runs for the goal.
	// Valid values are "daily", "weekly", "on-change", and "manual".
	// [Parse] defaults Schedule to "on-change" when front matter omits it.
	Schedule string `json:"schedule,omitempty"`

	// Agents holds an optional allowlist of agent personalities for the goal.
	// An empty slice allows any configured agent personality.
	Agents []string `json:"agents,omitempty"`

	// Eternal runs the goal continuously without a finite run deadline or turn
	// cap.
	// Eternal mode applies to both metric and judged goals and rotates sessions
	// as they age.
	// The scheduler starts a new run whenever an eternal goal has no active run.
	Eternal bool `json:"eternal,omitempty"`

	// AllowGoalEdits permits candidate commits to create, modify, or delete
	// other top-level .goals/*.md files.
	// The harness still rejects changes to the running goal's own file under
	// .goals/.
	AllowGoalEdits bool `json:"allowGoalEdits,omitempty"`
}

// Kind returns [KindMetric] when g defines a [Metric] section and [KindJudged]
// otherwise.
func (g *Goal) Kind() Kind {
	if g.Metric != nil {
		return KindMetric
	}
	return KindJudged
}

// Metric configures benchmark measurement parameters for a [KindMetric] goal.
type Metric struct {
	// Command holds the shell command that measures the metric from the
	// repository root.
	// The metric protocol parses the last non-empty stdout line as a bare
	// number, a number with a unit, or JSON.
	// [Parse] rejects a metric section whose Command is empty or whitespace.
	Command string `json:"command"`

	// Direction indicates whether smaller or larger metric values are better.
	// [Parse] requires Direction to be "lower" or "higher".
	Direction string `json:"direction"`

	// Unit holds an optional display label for metric measurements such as
	// "ns/op" or "ms".
	Unit string `json:"unit,omitempty"`

	// MinImprovement specifies an optional minimum change required for a
	// candidate to beat the baseline.
	// [Parse] accepts a finite number for an absolute threshold or a finite
	// number with a "%" suffix for a relative percentage.
	// An empty value accepts any improvement in [Metric.Direction].
	MinImprovement string `json:"minImprovement,omitempty"`

	// Runs specifies how many times a metric measurement repeats the command so
	// callers can take the median.
	// [Parse] defaults Runs to 1 when omitted and rejects values less than 1.
	Runs int `json:"runs,omitempty"`

	// Timeout specifies an optional maximum duration for one metric command
	// execution, such as "10m".
	Timeout string `json:"timeout,omitempty"`
}

// Budget holds configured duration and cost limits for a goal run.
type Budget struct {
	// MaxDuration specifies an optional Go duration string, such as "2h", that
	// sets the deadline for a non-eternal run.
	// The scheduler parses MaxDuration when creating a run and falls back to the
	// default run duration when it is empty.
	MaxDuration string `json:"maxDuration,omitempty"`

	// MaxCostUSD records an optional spending limit for a run in US dollars.
	// A zero value leaves the cost limit unset.
	MaxCostUSD float64 `json:"maxCostUSD,omitempty"`
}

type rawGoal struct {
	Metric         *rawMetric `json:"metric"`
	Verify         string     `json:"verify"`
	Budget         *rawBudget `json:"budget"`
	Schedule       string     `json:"schedule"`
	Agents         []string   `json:"agents"`
	Eternal        bool       `json:"eternal"`
	AllowGoalEdits bool       `json:"allowGoalEdits"`
}

type rawMetric struct {
	Command        string `json:"command"`
	Direction      string `json:"direction"`
	Unit           string `json:"unit"`
	MinImprovement string `json:"minImprovement"`
	Runs           *int   `json:"runs"`
	Timeout        string `json:"timeout"`
}

type rawBudget struct {
	MaxDuration string   `json:"maxDuration"`
	MaxCostUSD  *float64 `json:"maxCostUSD"`
}

// Parse parses and validates a goal definition from raw Markdown file bytes.
// The name argument must be safe in a git branch name and may contain only
// lowercase ASCII letters, digits, hyphens, underscores, and dots.
// Parse computes the SHA-256 hash of data and extracts any optional YAML front
// matter delimited by "---" lines.
// It rejects unknown front matter fields, applies default values, and
// validates the resulting [Goal].
func Parse(name string, data []byte) (*Goal, error) {
	if !isSafeGoalName(name) {
		return nil, fmt.Errorf("goals: invalid goal name %q: must be safe in a branch name (lower-case letters, digits, '-', '_', '.')", name)
	}

	h := sha256.Sum256(data)
	hash := hex.EncodeToString(h[:])

	yamlBytes, bodyBytes, hasFrontMatter, err := splitFrontMatter(data)
	if err != nil {
		return nil, err
	}

	g := &Goal{
		Name:     name,
		Body:     string(bodyBytes),
		Hash:     hash,
		Schedule: "on-change",
	}

	if !hasFrontMatter || len(bytes.TrimSpace(yamlBytes)) == 0 {
		return g, nil
	}

	var raw rawGoal
	if err := yaml.UnmarshalStrict(yamlBytes, &raw); err != nil {
		return nil, fmt.Errorf("goals: invalid front matter: %w", err)
	}

	// Schedule validation and defaulting
	if raw.Schedule != "" {
		switch raw.Schedule {
		case "daily", "weekly", "on-change", "manual":
			g.Schedule = raw.Schedule
		default:
			return nil, fmt.Errorf("goals: invalid schedule %q: must be one of daily, weekly, on-change, manual", raw.Schedule)
		}
	}

	g.Verify = raw.Verify
	g.Agents = raw.Agents
	g.Eternal = raw.Eternal
	g.AllowGoalEdits = raw.AllowGoalEdits

	if raw.Budget != nil {
		b := &Budget{
			MaxDuration: raw.Budget.MaxDuration,
		}
		if raw.Budget.MaxCostUSD != nil {
			b.MaxCostUSD = *raw.Budget.MaxCostUSD
		}
		g.Budget = b
	}

	if raw.Metric != nil {
		if strings.TrimSpace(raw.Metric.Command) == "" {
			return nil, fmt.Errorf("goals: metric section without command is an error")
		}

		if raw.Metric.Direction != "lower" && raw.Metric.Direction != "higher" {
			return nil, fmt.Errorf("goals: invalid metric direction %q: must be 'lower' or 'higher'", raw.Metric.Direction)
		}

		runs := 1
		if raw.Metric.Runs != nil {
			if *raw.Metric.Runs < 1 {
				return nil, fmt.Errorf("goals: invalid metric runs %d: must be at least 1", *raw.Metric.Runs)
			}
			runs = *raw.Metric.Runs
		}

		if raw.Metric.MinImprovement != "" {
			if !isValidMinImprovement(raw.Metric.MinImprovement) {
				return nil, fmt.Errorf("goals: invalid minImprovement %q: must be a number or percentage", raw.Metric.MinImprovement)
			}
		}

		g.Metric = &Metric{
			Command:        raw.Metric.Command,
			Direction:      raw.Metric.Direction,
			Unit:           raw.Metric.Unit,
			MinImprovement: raw.Metric.MinImprovement,
			Runs:           runs,
			Timeout:        raw.Metric.Timeout,
		}
	}

	return g, nil
}

// LoadDir reads every top-level .md file in dir from fsys and parses each one
// with [Parse].
// An empty dir defaults to ".".
// LoadDir ignores subdirectories and files without the .md suffix.
// It derives each goal name by stripping .md from the filename and returns the
// parsed goals sorted by [Goal.Name] in ascending order.
func LoadDir(fsys fs.FS, dir string) ([]*Goal, error) {
	if dir == "" {
		dir = "."
	}
	dir = path.Clean(dir)
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}

	goals := make([]*Goal, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fileName := entry.Name()
		if !strings.HasSuffix(fileName, ".md") {
			continue
		}

		goalName := strings.TrimSuffix(fileName, ".md")
		filePath := path.Join(dir, fileName)
		data, err := fs.ReadFile(fsys, filePath)
		if err != nil {
			return nil, err
		}

		g, err := Parse(goalName, data)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", filePath, err)
		}
		goals = append(goals, g)
	}

	sort.Slice(goals, func(i, j int) bool {
		return goals[i].Name < goals[j].Name
	})

	return goals, nil
}

func isSafeGoalName(name string) bool {
	if name == "" {
		return false
	}
	if name[0] == '-' || name[0] == '.' {
		return false
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func isValidMinImprovement(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if strings.HasSuffix(s, "%") {
		numStr := strings.TrimSpace(strings.TrimSuffix(s, "%"))
		if numStr == "" {
			return false
		}
		val, err := strconv.ParseFloat(numStr, 64)
		return err == nil && !math.IsNaN(val) && !math.IsInf(val, 0)
	}
	val, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsNaN(val) && !math.IsInf(val, 0)
}

func splitFrontMatter(data []byte) (yamlBytes []byte, bodyBytes []byte, hasFrontMatter bool, err error) {
	content := data
	if bytes.HasPrefix(content, []byte("\xef\xbb\xbf")) {
		content = content[3:]
	}

	if len(content) == 0 {
		return nil, content, false, nil
	}

	firstLine := content
	var rest []byte
	idx := bytes.IndexByte(content, '\n')
	if idx != -1 {
		firstLine = content[:idx]
		rest = content[idx+1:]
	}

	if string(bytes.TrimRight(firstLine, " \t\r")) != "---" {
		return nil, content, false, nil
	}

	// Front matter delimiter found on line 1.
	if rest == nil {
		return nil, nil, true, fmt.Errorf("goals: unclosed front matter")
	}

	lineStart := 0
	for lineStart <= len(rest) {
		if lineStart == len(rest) {
			break
		}
		var line []byte
		var nextLineStart int
		newlineIdx := bytes.IndexByte(rest[lineStart:], '\n')
		if newlineIdx == -1 {
			line = rest[lineStart:]
			nextLineStart = len(rest)
		} else {
			line = rest[lineStart : lineStart+newlineIdx]
			nextLineStart = lineStart + newlineIdx + 1
		}

		if string(bytes.TrimRight(line, " \t\r")) == "---" {
			// Found closing delimiter
			yamlBytes = rest[:lineStart]
			bodyBytes = rest[nextLineStart:]
			return yamlBytes, bodyBytes, true, nil
		}

		lineStart = nextLineStart
	}

	return nil, nil, true, fmt.Errorf("goals: unclosed front matter")
}
