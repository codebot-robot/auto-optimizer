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
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// ErrBranchMoved reports that a push failed because the remote branch moved.
var ErrBranchMoved = errors.New("remote branch moved")

// BranchMovedError describes a push failure when a concurrent update moves the
// remote branch.
type BranchMovedError struct {
	// Branch is the short branch name that failed to push.
	Branch string
	// Remote is the host or scheme label identifying the remote repository.
	Remote string
	// Err is the underlying transport or push error, if any.
	Err error
}

// Error formats the branch movement failure message.
func (e *BranchMovedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("remote branch %s on %s moved: %v", e.Branch, e.Remote, e.Err)
	}
	return fmt.Sprintf("remote branch %s on %s moved", e.Branch, e.Remote)
}

// Is reports whether target matches [ErrBranchMoved] or an error in Err's chain.
func (e *BranchMovedError) Is(target error) bool {
	return target == ErrBranchMoved || (e.Err != nil && errors.Is(e.Err, target))
}

// Unwrap returns the underlying push error.
func (e *BranchMovedError) Unwrap() error {
	return e.Err
}

// PushPackfileOptions configures a [PushPackfile] operation.
type PushPackfileOptions struct {
	// RemoteURL is the destination git repository URL.
	RemoteURL string
	// Branch is the destination branch name, such as "auto-optimizer/<goal>/<run-id>".
	Branch string
	// Tip is the commit hash to publish on Branch.
	Tip plumbing.Hash
	// Base is the ancestor commit hash that Tip must reach through the imported
	// commits. Leave Base as the zero hash to skip the ancestry check.
	Base plumbing.Hash
	// Packfile streams the git packfile containing commits to publish.
	Packfile io.Reader
	// Credentials supplies HTTP basic auth for the push. Leave nil for unauthenticated remotes.
	Credentials PushCredentialer
	// ForceWithLease allows non-fast-forward updates when the remote branch tip
	// still matches the hash discovered before pushing.
	ForceWithLease bool
}

// PushPackfile imports opts.Packfile into a temporary bare repository and
// pushes opts.Tip to opts.Branch on the remote. When opts.Base is non-zero, it
// verifies that opts.Tip reaches opts.Base before pushing. It guards existing
// remote branches against concurrent updates and returns [BranchMovedError]
// when the remote tip moves or rejects a non-fast-forward update. When
// opts.ForceWithLease is true, PushPackfile allows non-fast-forward updates as
// long as the remote branch tip still matches the hash listed before pushing.
func PushPackfile(ctx context.Context, opts PushPackfileOptions) error {
	repo, err := ParseGitRepo(opts.RemoteURL)
	if err != nil {
		return err
	}
	if opts.Credentials != nil {
		username, password := opts.Credentials.PushCredentials(repo.URL())
		if username != "" || password != "" {
			repo = repo.WithBasicAuth(username, password)
		}
	}
	scoped.Log(ctx).Info("pushing packfile to remote", "repo", repo, "branch", opts.Branch)

	tmpDir, err := os.MkdirTemp("", "ao-push-*")
	if err != nil {
		return fmt.Errorf("creating temporary directory: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			scoped.Log(ctx).V(2).Info("failed to remove temporary directory", "path", tmpDir, "error", rmErr)
		}
	}()

	r, err := git.PlainInit(tmpDir, true)
	if err != nil {
		return fmt.Errorf("initializing bare repository: %w", err)
	}

	rem, err := r.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{repo.URL()},
	})
	if err != nil {
		return fmt.Errorf("creating remote origin: %w", err)
	}

	auth := repo.transportAuth()

	branch := strings.TrimPrefix(opts.Branch, "refs/heads/")
	branchRef := plumbing.ReferenceName("refs/heads/" + branch)

	// List remote first to discover current branch hash for force-with-lease.
	remoteRefs, err := rem.ListContext(ctx, &git.ListOptions{
		Auth: auth,
	})
	if err != nil && !errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return fmt.Errorf("listing remote %s refs: %w", repo, err)
	}

	var requireRemoteRefs []config.RefSpec
	for _, ref := range remoteRefs {
		if ref.Name() == branchRef {
			requireRemoteRefs = []config.RefSpec{
				config.RefSpec(fmt.Sprintf("%s:%s", ref.Hash().String(), branchRef.String())),
			}
			break
		}
	}

	// Fetch remote's branches so Base and its history exist locally.
	err = r.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		Auth:       auth,
		RefSpecs:   []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"},
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) && !errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return fmt.Errorf("fetching remote %s: %w", repo, err)
	}

	if err := packfile.UpdateObjectStorage(r.Storer, opts.Packfile); err != nil {
		return fmt.Errorf("importing packfile: %w", err)
	}

	tipCommit, err := r.CommitObject(opts.Tip)
	if err != nil {
		return fmt.Errorf("tip commit %s is missing after import: %w", opts.Tip, err)
	}

	if opts.Base != plumbing.ZeroHash {
		baseCommit, err := r.CommitObject(opts.Base)
		if err != nil {
			return fmt.Errorf("base commit %s is missing: %w", opts.Base, err)
		}

		isAncestor, err := baseCommit.IsAncestor(tipCommit)
		if err != nil {
			return fmt.Errorf("checking if tip %s reaches base %s: %w", opts.Tip, opts.Base, err)
		}
		if !isAncestor {
			return fmt.Errorf("tip commit %s does not reach base commit %s", opts.Tip, opts.Base)
		}
	}

	if err := r.Storer.SetReference(plumbing.NewHashReference(branchRef, opts.Tip)); err != nil {
		return fmt.Errorf("setting reference %s: %w", branchRef, err)
	}

	refSpec := fmt.Sprintf("%s:%s", branchRef.String(), branchRef.String())
	if opts.ForceWithLease {
		refSpec = "+" + refSpec
	}

	pushOpts := &git.PushOptions{
		RemoteName:        "origin",
		Auth:              auth,
		RefSpecs:          []config.RefSpec{config.RefSpec(refSpec)},
		RequireRemoteRefs: requireRemoteRefs,
		Force:             false,
	}

	if err := r.PushContext(ctx, pushOpts); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		if strings.Contains(err.Error(), "required to be") || strings.Contains(err.Error(), "non-fast-forward") {
			return &BranchMovedError{
				Branch: branch,
				Remote: repo.URL(),
				Err:    err,
			}
		}
		return fmt.Errorf("pushing to %s: %w", repo, err)
	}

	return nil
}
