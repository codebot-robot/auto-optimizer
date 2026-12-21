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
	"net/mail"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

// ErrAuthorMismatch reports that a commit author or committer email does not
// match the expected git author.
var ErrAuthorMismatch = errors.New("commit author or committer email does not match expected git author")

// StatusKind identifies the category of an entry from git status porcelain v2.
type StatusKind string

const (
	// StatusOrdinary marks a tracked file with ordinary staged or unstaged
	// changes.
	StatusOrdinary StatusKind = "ordinary"

	// StatusRenamed marks a renamed or copied tracked file.
	StatusRenamed StatusKind = "renamed"

	// StatusUnmerged marks a file with unresolved merge conflicts.
	StatusUnmerged StatusKind = "unmerged"

	// StatusUntracked marks an untracked file in the working tree.
	StatusUntracked StatusKind = "untracked"
)

// StatusEntry describes a file entry from git status in the working tree or
// index.
type StatusEntry struct {
	// Path is the repository-relative file path.
	// For [StatusRenamed] entries, Path holds the destination path.
	Path string

	// Kind classifies the entry according to its git status porcelain v2 record
	// type.
	Kind StatusKind

	// Staged reports whether the entry has changes in the git index.
	Staged bool

	// Unstaged reports whether the entry has changes in the working tree.
	Unstaged bool
}

// Git executes git commands inside a sandbox for a single repository directory.
type Git struct {
	sandbox tools.Sandbox
	repoDir string
}

// NewGit returns a [Git] helper bound to sandbox and repoDir.
func NewGit(sandbox tools.Sandbox, repoDir string) *Git {
	return &Git{sandbox: sandbox, repoDir: repoDir}
}

// Git returns a [Git] helper bound to s and repoDir.
func (s *Sandbox) Git(repoDir string) *Git {
	return NewGit(s, repoDir)
}

// RunWithOptions runs git -C repoDir with opts in the bound sandbox.
// It returns an error when g or its sandbox is nil.
// When git exits with a non-zero status, it returns an error that includes
// trimmed stderr if present.
func (g *Git) RunWithOptions(ctx context.Context, opts tools.ExecCommandOptions) (*tools.ExecCommandResult, error) {
	if g == nil || g.sandbox == nil {
		return nil, errors.New("sandbox is required")
	}
	opts.Command = append([]string{"git", "-C", g.repoDir}, opts.Command...)
	res, err := g.sandbox.ExecCommand(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(opts.Command[3:], " "), err)
	}
	if res.ExitCode != 0 {
		if stderr := strings.TrimSpace(res.Stderr); stderr != "" {
			return nil, fmt.Errorf("git %s failed with exit code %d: %s", strings.Join(opts.Command[3:], " "), res.ExitCode, stderr)
		}
		return nil, fmt.Errorf("git %s failed with exit code %d", strings.Join(opts.Command[3:], " "), res.ExitCode)
	}
	return res, nil
}

// Run executes git with args in the bound repository via [Git.RunWithOptions].
func (g *Git) Run(ctx context.Context, args ...string) (*tools.ExecCommandResult, error) {
	return g.RunWithOptions(ctx, tools.ExecCommandOptions{Command: args})
}

// Status runs git status in NUL-delimited porcelain v2 format with all
// untracked files included.
// It parses the command output with [ParseStatus].
func (g *Git) Status(ctx context.Context) ([]StatusEntry, error) {
	res, err := g.Run(ctx, "status", "--porcelain=v2", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	return ParseStatus(res.Stdout)
}

// Clean reports whether entries contains no status records.
func Clean(entries []StatusEntry) bool {
	return len(entries) == 0
}

// Clean queries [Git.Status] and reports whether the working tree and index
// have no entries.
func (g *Git) Clean(ctx context.Context) (bool, error) {
	entries, err := g.Status(ctx)
	return len(entries) == 0, err
}

func validateRevision(name, rev string) error {
	trimmed := strings.TrimSpace(rev)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("invalid %s revision %q", name, rev)
	}
	return nil
}

// ChangedPaths returns repository-relative file paths that differ between from
// and to.
// It rejects empty or flag-like revisions.
// It disables rename detection and replace refs so callers observe every
// original and destination path in the actual commit trees.
func (g *Git) ChangedPaths(ctx context.Context, from, to string) ([]string, error) {
	if err := validateRevision("from", from); err != nil {
		return nil, err
	}
	if err := validateRevision("to", to); err != nil {
		return nil, err
	}
	res, err := g.Run(ctx, "--no-replace-objects", "diff", "--no-renames", "--name-only", "-z", from, to)
	if err != nil {
		return nil, err
	}
	if res.Stdout == "" {
		return nil, nil
	}
	var paths []string
	for _, p := range strings.Split(res.Stdout, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// RevParse resolves rev as a commit object using rev^{commit} and returns its
// full commit SHA.
// It rejects empty or flag-like revisions and fails when git produces empty
// output.
func (g *Git) RevParse(ctx context.Context, rev string) (string, error) {
	if err := validateRevision("target", rev); err != nil {
		return "", err
	}
	res, err := g.Run(ctx, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(res.Stdout)
	if sha == "" {
		return "", fmt.Errorf("git rev-parse %s returned empty sha", rev)
	}
	return sha, nil
}

// VerifyCommitAuthors verifies that every commit in base..HEAD has both an
// author email and a committer email matching expectedAuthor.
// It parses expectedAuthor as an RFC 5322 address and compares email addresses
// case-insensitively.
// It ignores git replace refs and returns an error wrapping [ErrAuthorMismatch]
// when any commit does not match.
func (g *Git) VerifyCommitAuthors(ctx context.Context, base, expectedAuthor string) error {
	addr, err := mail.ParseAddress(expectedAuthor)
	if err != nil {
		return fmt.Errorf("invalid expected author %q: %w", expectedAuthor, err)
	}
	if err := validateRevision("base", base); err != nil {
		return err
	}

	res, err := g.Run(ctx, "--no-replace-objects", "log", "--format=%H%x09%ae%x09%ce", base+"..HEAD")
	if err != nil {
		return err
	}

	for line := range strings.SplitSeq(res.Stdout, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return fmt.Errorf("malformed git log output: %q", line)
		}
		sha, authorEmail, committerEmail := fields[0], fields[1], fields[2]
		authorOK := strings.EqualFold(authorEmail, addr.Address)
		committerOK := strings.EqualFold(committerEmail, addr.Address)
		switch {
		case !authorOK && !committerOK:
			return fmt.Errorf("%w: commit %s has author email %q and committer email %q, expected %q", ErrAuthorMismatch, sha, authorEmail, committerEmail, addr.Address)
		case !authorOK:
			return fmt.Errorf("%w: commit %s has author email %q, expected %q", ErrAuthorMismatch, sha, authorEmail, addr.Address)
		case !committerOK:
			return fmt.Errorf("%w: commit %s has committer email %q, expected %q", ErrAuthorMismatch, sha, committerEmail, addr.Address)
		}
	}
	return nil
}

// ParseStatus parses NUL-delimited git status --porcelain=v2 -z output into
// [StatusEntry] values.
// It skips header lines starting with # and ignored-file entries starting with
// !.
// It returns an error on malformed or unrecognized records.
func ParseStatus(stdout string) ([]StatusEntry, error) {
	if stdout == "" {
		return nil, nil
	}
	parts := strings.Split(stdout, "\x00")
	var entries []StatusEntry
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if part == "" {
			continue
		}
		switch {
		case strings.HasPrefix(part, "1 "):
			tokens := strings.SplitN(part, " ", 9)
			if len(tokens) < 9 {
				return nil, fmt.Errorf("malformed ordinary status entry: %q", part)
			}
			xy := tokens[1]
			entries = append(entries, StatusEntry{
				Path:     tokens[8],
				Kind:     StatusOrdinary,
				Staged:   len(xy) > 0 && xy[0] != '.',
				Unstaged: len(xy) > 1 && xy[1] != '.',
			})
		case strings.HasPrefix(part, "2 "):
			tokens := strings.SplitN(part, " ", 10)
			if len(tokens) < 10 || i+1 >= len(parts) || parts[i+1] == "" {
				return nil, fmt.Errorf("malformed renamed status entry: %q", part)
			}
			i++
			xy := tokens[1]
			entries = append(entries, StatusEntry{
				Path:     tokens[9],
				Kind:     StatusRenamed,
				Staged:   len(xy) > 0 && xy[0] != '.',
				Unstaged: len(xy) > 1 && xy[1] != '.',
			})
		case strings.HasPrefix(part, "u "):
			tokens := strings.SplitN(part, " ", 11)
			if len(tokens) < 11 {
				return nil, fmt.Errorf("malformed unmerged status entry: %q", part)
			}
			entries = append(entries, StatusEntry{Path: tokens[10], Kind: StatusUnmerged, Staged: true, Unstaged: true})
		case strings.HasPrefix(part, "? "):
			entries = append(entries, StatusEntry{Path: strings.TrimPrefix(part, "? "), Kind: StatusUntracked, Unstaged: true})
		case strings.HasPrefix(part, "! ") || strings.HasPrefix(part, "#"):
			continue
		default:
			return nil, fmt.Errorf("unrecognized status entry: %q", part)
		}
	}
	return entries, nil
}
