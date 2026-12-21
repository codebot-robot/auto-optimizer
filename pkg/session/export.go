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

// ExportOptions configures how [ExportCommits] validates and packs sandbox
// commits.
type ExportOptions struct {
	// RepoDir is the path to the git repository inside the sandbox.
	// When empty, [ExportCommits] defaults it to /workspace/repo.
	RepoDir string

	// Base is the required base commit SHA against which [ExportCommits] diffs
	// HEAD and builds the packfile.
	// It must contain 7 to 64 lowercase hexadecimal characters.
	Base string

	// DestDir is the required local directory where [ExportCommits] writes the
	// generated packfile.
	// [ExportCommits] creates missing parent directories with mode 0700.
	DestDir string

	// ExpectedAuthor holds an optional RFC 5322 git identity for verifying
	// commit author and committer emails.
	// When non-empty, [ExportCommits] checks every commit in Base..HEAD with
	// [Git.VerifyCommitAuthors].
	ExpectedAuthor string

	// AllowGoalEdits permits commits to create or modify top-level .goals/*.md
	// files other than the running goal.
	// When GoalName is empty, [ExportCommits] rejects all changes under .goals/
	// even if AllowGoalEdits is true.
	AllowGoalEdits bool

	// GoalName names the running goal without its .md suffix.
	// [ExportCommits] always rejects edits to .goals/<GoalName>.md using
	// case-insensitive matching so a run cannot modify its own goal definition.
	GoalName string
}

// ExportResult holds the commit tip and packfile path that [ExportCommits]
// produces.
type ExportResult struct {
	// Tip is the validated full commit SHA of HEAD in the sandbox repository.
	Tip string

	// PackfilePath is the local filesystem path to the pack-<Tip>.pack file
	// inside [ExportOptions.DestDir].
	PackfilePath string
}

var (
	// ErrNoChanges reports that the sandbox repository has no file changes
	// between [ExportOptions.Base] and HEAD.
	ErrNoChanges = errors.New("no changes against base commit")

	// ErrGoalsChanged reports that exported commits include a disallowed change
	// under .goals/.
	ErrGoalsChanged = errors.New("changes under .goals/ are not allowed")

	// ErrUncommittedChanges reports that the sandbox repository has uncommitted
	// or untracked working tree changes.
	ErrUncommittedChanges = errors.New("uncommitted changes in repository")
)

// ExportCommits delegates to [ExportCommits] using s as the target sandbox.
// It returns an error when s is nil.
func (s *Sandbox) ExportCommits(ctx context.Context, opts ExportOptions) (*ExportResult, error) {
	if s == nil {
		return nil, errors.New("sandbox is required")
	}
	return ExportCommits(ctx, s, opts)
}

// ExportCommits validates sandbox commits in opts.Base..HEAD and writes a
// self-contained git packfile to opts.DestDir.
// It returns [ErrUncommittedChanges] for dirty working trees, [ErrNoChanges]
// when no paths differ from opts.Base, and [ErrGoalsChanged] for disallowed
// edits under .goals/.
// When opts.ExpectedAuthor is non-empty, it checks commit author and committer
// emails with [Git.VerifyCommitAuthors].
// It disables git replace refs and rename detection during inspection.
// It publishes the packfile atomically through a temporary file rename.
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
