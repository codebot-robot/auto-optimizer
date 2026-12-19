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

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

var validCommitSHA = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// ExportOptions holds options for exporting commits from the sandbox.
type ExportOptions struct {
	RepoDir        string // default /workspace/repo
	Base           string // base commit SHA
	DestDir        string // local directory for the packfile
	ExpectedAuthor string // optional expected git author ("Name <email>")
	AllowGoalEdits bool   // allow creating or modifying other .goals/*.md files
	GoalName       string // running goal name; .goals/<GoalName>.md is always forbidden
}

// ExportResult holds the result of exporting commits from the sandbox.
type ExportResult struct {
	Tip          string
	PackfilePath string
}

var (
	// ErrNoChanges is returned when the sandbox's git diff against base is empty.
	ErrNoChanges = errors.New("no changes against base commit")

	// ErrGoalsChanged is returned when the sandbox made a disallowed change under .goals/.
	ErrGoalsChanged = errors.New("changes under .goals/ are not allowed")

	// ErrUncommittedChanges is returned when the sandbox repository has uncommitted changes.
	ErrUncommittedChanges = errors.New("uncommitted changes in repository")
)

// ExportCommits verifies that there are no uncommitted changes, checks that
// changes against Base exist and obey the .goals/ edit policy, verifies commit
// authors when ExpectedAuthor is set, and streams a git packfile containing
// all objects between Base and HEAD to a local file in DestDir.
func (s *Sandbox) ExportCommits(ctx context.Context, opts ExportOptions) (*ExportResult, error) {
	if s == nil {
		return nil, errors.New("sandbox is required")
	}
	return ExportCommits(ctx, s, opts)
}

// ExportCommits verifies that there are no uncommitted changes, checks that
// changes against Base exist and obey the .goals/ edit policy, verifies commit
// authors when ExpectedAuthor is set, and streams a git packfile containing
// all objects between Base and HEAD to a local file in DestDir.
func ExportCommits(ctx context.Context, sb tools.Sandbox, opts ExportOptions) (*ExportResult, error) {
	log := scoped.Log(ctx)
	if sb == nil {
		return nil, errors.New("sandbox is required")
	}
	repoDir := opts.RepoDir
	if repoDir == "" {
		repoDir = "/workspace/repo"
	}
	if !validCommitSHA.MatchString(opts.Base) {
		return nil, fmt.Errorf("invalid base commit SHA: %q", opts.Base)
	}
	if opts.DestDir == "" {
		return nil, errors.New("destination directory is required")
	}

	git := NewGit(sb, repoDir)

	// 1. Verify there are no uncommitted changes.
	status, err := git.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	if len(status) > 0 {
		return nil, ErrUncommittedChanges
	}

	// 2. Check diff against base commit with rename detection and replace refs
	// disabled so renames out of .goals/ and refs/replace/ cannot hide changes.
	changedPaths, err := git.ChangedPaths(ctx, opts.Base, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only: %w", err)
	}
	if len(changedPaths) == 0 {
		return nil, ErrNoChanges
	}

	for _, p := range changedPaths {
		if err := validateGoalPath(p, opts.AllowGoalEdits, opts.GoalName); err != nil {
			return nil, err
		}
	}

	// 3. Verify commit author and committer emails when ExpectedAuthor is set.
	if opts.ExpectedAuthor != "" {
		if err := git.VerifyCommitAuthors(ctx, opts.Base, opts.ExpectedAuthor); err != nil {
			return nil, err
		}
	}

	// 4. Read and validate Tip with git rev-parse HEAD before using it in a filename.
	tip, err := git.RevParse(ctx, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	if !validCommitSHA.MatchString(tip) {
		return nil, fmt.Errorf("invalid tip commit SHA: %q", tip)
	}

	// 5. Produce the packfile by streaming stdout to a unique temporary file in DestDir.
	revListRes, err := git.Run(ctx, "--no-replace-objects", "rev-list", "--objects", opts.Base+"..HEAD")
	if err != nil {
		return nil, fmt.Errorf("git rev-list: %w", err)
	}

	if err := os.MkdirAll(opts.DestDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create destination directory: %w", err)
	}

	packFilename := filepath.Join(opts.DestDir, fmt.Sprintf("pack-%s.pack", tip))
	tmpFile, err := os.CreateTemp(opts.DestDir, fmt.Sprintf(".pack-%s-*.tmp", tip))
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary packfile in %s: %w", opts.DestDir, err)
	}
	tmpFilename := tmpFile.Name()

	tmpClosed := false
	shouldDeleteTempFile := true
	defer func() {
		if !tmpClosed {
			if closeErr := tmpFile.Close(); closeErr != nil {
				log.V(2).Info("failed to close temporary packfile", "path", tmpFilename, "error", closeErr)
			}
		}
		if shouldDeleteTempFile {
			if removeErr := os.Remove(tmpFilename); removeErr != nil && !os.IsNotExist(removeErr) {
				log.V(2).Info("unable to remove temporary packfile", "path", tmpFilename, "error", removeErr)
			}
		}
	}()

	_, err = git.RunWithOptions(ctx, tools.ExecCommandOptions{
		Command: []string{"pack-objects", "--stdout", "--no-thin", "-q"},
		Stdin:   strings.NewReader(revListRes.Stdout),
		Stdout:  tmpFile,
	})
	if err != nil {
		return nil, fmt.Errorf("packfile generation failed: %w", err)
	}

	if err := tmpFile.Sync(); err != nil {
		return nil, fmt.Errorf("failed to sync temporary packfile: %w", err)
	}
	tmpClosed = true
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("failed to close temporary packfile: %w", err)
	}
	if err := os.Rename(tmpFilename, packFilename); err != nil {
		return nil, fmt.Errorf("failed to rename temporary packfile to final path: %w", err)
	}
	shouldDeleteTempFile = false

	return &ExportResult{
		Tip:          tip,
		PackfilePath: packFilename,
	}, nil
}

func validateGoalPath(p string, allowGoalEdits bool, selfGoalName string) error {
	clean := path.Clean(strings.TrimPrefix(p, "./"))
	if clean != ".goals" && !strings.HasPrefix(clean, ".goals/") {
		return nil
	}
	if !allowGoalEdits || selfGoalName == "" {
		return ErrGoalsChanged
	}
	if clean == ".goals" {
		return fmt.Errorf("%w: %s is not a top-level .goals/*.md file", ErrGoalsChanged, clean)
	}
	rel := strings.TrimPrefix(clean, ".goals/")
	if strings.Contains(rel, "/") || !strings.HasSuffix(rel, ".md") || rel == ".md" {
		return fmt.Errorf("%w: %s is not a top-level .goals/*.md file", ErrGoalsChanged, clean)
	}
	if strings.EqualFold(rel, selfGoalName+".md") {
		return fmt.Errorf("%w: cannot modify running goal %s", ErrGoalsChanged, clean)
	}
	return nil
}
