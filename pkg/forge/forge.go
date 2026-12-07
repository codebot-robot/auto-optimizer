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

// Package forge defines interfaces and implementations for remote git
// repositories and forge hosts.
//
// # Ref advertisement and caching
//
// [GitRemote] implements ListRefs and DefaultBranch for HTTP and HTTPS remotes
// over smart HTTP using net/http. It negotiates Git protocol v2 and falls back
// to protocol v0 when a server does not support v2.
//
// Neither GitHub nor a standard git http-backend returns an ETag header for
// /info/refs?service=git-upload-pack or /git-upload-pack responses. Both servers
// emit Cache-Control no-cache directives. Conditional If-None-Match requests
// therefore cannot bypass ref listing against those servers. When a server or
// proxy returns an ETag, [GitRemote] caches it and sends If-None-Match on later
// polls. A 304 Not Modified response lets [GitRemote] reuse the cached refs
// without re-parsing.
//
// For non-HTTP remotes such as local paths or file URLs, [GitRemote] delegates
// ref listing to go-git so offline workflows and tests keep working.
package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
)

// Forge abstracts git repository operations such as listing refs and fetching
// file trees.
type Forge interface {
	// ListRefs queries the remote repository and returns a map from reference
	// names to commit SHAs.
	ListRefs(ctx context.Context, repoURL string) (map[string]string, error)

	// FetchTree fetches the repository tree at commit as an [fs.FS].
	// When prefix is non-empty, FetchTree reads only files under prefix and
	// skips blobs outside that path. When prefix is empty, FetchTree fetches
	// every file in the tree.
	FetchTree(ctx context.Context, repoURL string, commit string, prefix string) (fs.FS, error)

	// DefaultBranch returns the default branch name of the remote repository,
	// such as "main".
	DefaultBranch(ctx context.Context, repoURL string) (string, error)
}

// PathMatchesPrefix reports whether filePath falls under prefix.
// An empty prefix, ".", or "/" matches all paths.
func PathMatchesPrefix(filePath, prefix string) bool {
	cleanPrefix := path.Clean(strings.TrimPrefix(prefix, "/"))
	if cleanPrefix == "." || cleanPrefix == "" {
		return true
	}
	cleanPath := path.Clean(strings.TrimPrefix(filePath, "/"))
	return cleanPath == cleanPrefix || strings.HasPrefix(cleanPath, cleanPrefix+"/")
}

// ChangeRequestCreator opens and lists pull requests on a forge.
type ChangeRequestCreator interface {
	// OpenPullRequest opens a pull request on the forge repository.
	OpenPullRequest(ctx context.Context, repoURL, head, base, title, body string) (*PullRequest, error)

	// ListPullRequests returns pull requests for repoURL. When headPrefix is
	// non-empty, it returns only pull requests whose head branch starts with
	// headPrefix.
	ListPullRequests(ctx context.Context, repoURL, headPrefix string) ([]PullRequest, error)
}

// PullRequestReader reads full details for a pull request, including comments,
// reviews, and CI check runs.
type PullRequestReader interface {
	// GetPullRequest fetches pull request metadata, comments, reviews, and check runs.
	GetPullRequest(ctx context.Context, repoURL string, number int) (*PullRequestDetails, error)
}

// CheckRunLister lists CI check run summaries for a commit without fetching
// individual annotation bodies.
type CheckRunLister interface {
	// ListCheckRuns lists check runs for commitSHA in repoURL.
	ListCheckRuns(ctx context.Context, repoURL, commitSHA string) ([]CheckRun, error)
}

// PullRequestCommenter posts top-level pull request comments and inline review replies.
type PullRequestCommenter interface {
	// CreatePullRequestComment posts a top-level comment when replyTo is 0,
	// or replies to the inline review comment identified by replyTo when positive.
	CreatePullRequestComment(ctx context.Context, repoURL string, number int, body string, replyTo int64) (*PullRequestComment, error)
}

// PullRequestUpdater updates the title and body of an existing pull request.
type PullRequestUpdater interface {
	// UpdatePullRequest updates the title and body of the pull request identified by number.
	// Nil fields remain unchanged on the forge.
	UpdatePullRequest(ctx context.Context, repoURL string, number int, title, body *string) (*PullRequest, error)
}

// PushCredentialer supplies HTTP basic auth credentials for control-plane git
// pushes.
type PushCredentialer interface {
	// PushCredentials returns the username and password for pushing to repoURL.
	PushCredentials(repoURL string) (username, password string)
}

// PullRequest represents a pull request on a forge.
type PullRequest struct {
	// Number is the forge-assigned pull request number.
	Number int `json:"number"`
	// Title is the pull request title.
	Title string `json:"title"`
	// Body is the pull request description.
	Body string `json:"body"`
	// Head is the source branch name.
	Head string `json:"head"`
	// HeadSHA is the latest commit SHA on the head branch.
	HeadSHA string `json:"headSHA,omitempty"`
	// Base is the target branch name.
	Base string `json:"base"`
	// URL is the web URL of the pull request.
	URL string `json:"url"`
	// State is the lifecycle state from the forge, such as "open" or "closed".
	State string `json:"state"`
	// Merged reports whether the forge merged the pull request.
	Merged bool `json:"merged"`
	// UpdatedAt is the timestamp when the forge last updated the pull request.
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// PullRequestComment represents a top-level issue comment on a pull request.
type PullRequestComment struct {
	// ID is the forge-assigned comment identifier.
	ID int64 `json:"id"`
	// Author is the username that posted the comment.
	Author string `json:"author,omitempty"`
	// Body is the comment text.
	Body string `json:"body"`
	// CreatedAt is the timestamp when the author posted the comment.
	CreatedAt time.Time `json:"createdAt,omitempty"`
	// UpdatedAt is the timestamp when the comment last changed.
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// PullRequestReviewComment represents an inline review comment on a pull request diff.
type PullRequestReviewComment struct {
	// ID is the forge-assigned review comment identifier.
	ID int64 `json:"id"`
	// InReplyToID holds the parent review comment ID when this comment is a reply.
	InReplyToID int64 `json:"inReplyToID,omitempty"`
	// Author is the username that posted the review comment.
	Author string `json:"author,omitempty"`
	// Path is the repository-relative file path for the comment.
	Path string `json:"path,omitempty"`
	// Line is the line number in the file where the review comment appears.
	Line int `json:"line,omitempty"`
	// DiffHunk holds the surrounding diff context from the forge.
	DiffHunk string `json:"diffHunk,omitempty"`
	// Body is the review comment text.
	Body string `json:"body"`
	// CreatedAt is the timestamp when the author posted the review comment.
	CreatedAt time.Time `json:"createdAt,omitempty"`
	// UpdatedAt is the timestamp when the review comment last changed.
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// PullRequestReview represents a review submitted on a pull request.
type PullRequestReview struct {
	// ID is the forge-assigned review identifier.
	ID int64 `json:"id"`
	// Author is the username that submitted the review.
	Author string `json:"author,omitempty"`
	// State is the review outcome from the forge, such as "APPROVED" or "CHANGES_REQUESTED".
	State string `json:"state"`
	// Body holds the optional summary text submitted with the review.
	Body string `json:"body,omitempty"`
	// SubmittedAt is the timestamp when the author submitted the review.
	SubmittedAt time.Time `json:"submittedAt,omitempty"`
}

// CheckRunAnnotation represents a line-level annotation reported by a CI check run.
type CheckRunAnnotation struct {
	// Path is the repository-relative file path that the annotation references.
	Path string `json:"path,omitempty"`
	// StartLine is the first line number covered by the annotation.
	StartLine int `json:"startLine,omitempty"`
	// EndLine is the last line number covered by the annotation.
	EndLine int `json:"endLine,omitempty"`
	// Level is the annotation severity from the forge, such as "warning" or "failure".
	Level string `json:"level,omitempty"`
	// Title holds an optional short summary of the annotation.
	Title string `json:"title,omitempty"`
	// Message holds the detailed diagnostic text for the annotation.
	Message string `json:"message"`
}

// CheckRun represents a CI check run for a pull request head commit.
type CheckRun struct {
	// Name is the CI check name.
	Name string `json:"name"`
	// Status is the execution state of the check, such as "queued", "in_progress", or "completed".
	Status string `json:"status"`
	// Conclusion is the final result of a completed check, such as "success" or "failure".
	Conclusion string `json:"conclusion,omitempty"`
	// DetailsURL is the web URL for the check run details.
	DetailsURL string `json:"detailsURL,omitempty"`
	// AnnotationCount reports how many annotations the check run produced.
	AnnotationCount int `json:"annotationCount,omitempty"`
	// Annotations holds line-level diagnostics fetched for the check run.
	Annotations []CheckRunAnnotation `json:"annotations,omitempty"`
}

// PullRequestDetails holds pull request metadata alongside comments, reviews, and check runs.
type PullRequestDetails struct {
	PullRequest
	// Mergeable reports whether the forge considers the pull request mergeable, or nil when unknown.
	Mergeable *bool `json:"mergeable,omitempty"`
	// MergeableState holds the forge mergeability state string, such as "clean" or "dirty".
	MergeableState string `json:"mergeableState,omitempty"`
	// Comments holds top-level issue comments on the pull request.
	Comments []PullRequestComment `json:"comments,omitempty"`
	// ReviewComments holds inline review comments on the pull request diff.
	ReviewComments []PullRequestReviewComment `json:"reviewComments,omitempty"`
	// Reviews holds submitted pull request reviews.
	Reviews []PullRequestReview `json:"reviews,omitempty"`
	// Checks holds CI check runs reported for the pull request head commit.
	Checks []CheckRun `json:"checks,omitempty"`
}

// ErrPullRequestExists reports that an open pull request already exists for the
// requested head and base branches.
var ErrPullRequestExists = errors.New("pull request already exists")

// PullRequestExistsError describes a conflict when an open pull request already
// exists for a head and base branch pair.
type PullRequestExistsError struct {
	// Repo is the repository URL where the conflict occurred.
	Repo string
	// Head is the source branch name.
	Head string
	// Base is the target branch name.
	Base string
	// Message holds optional detail from the forge.
	Message string
}

// Error formats the pull request conflict message.
func (e *PullRequestExistsError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("pull request already exists for %s (%s -> %s): %s", e.Repo, e.Head, e.Base, e.Message)
	}
	return fmt.Sprintf("pull request already exists for %s (%s -> %s)", e.Repo, e.Head, e.Base)
}

// Is reports whether target matches [ErrPullRequestExists].
func (e *PullRequestExistsError) Is(target error) bool {
	return target == ErrPullRequestExists
}

// ErrRateLimitExceeded reports that remaining forge API quota fell below the
// configured safety floor.
var ErrRateLimitExceeded = errors.New("rate limit floor reached")

// RateLimitFloorError describes a skipped forge call because remaining API
// quota fell below the configured floor.
type RateLimitFloorError struct {
	// Remaining is the remaining API call count from the forge.
	Remaining int
	// Floor is the minimum remaining quota the client requires before making read calls.
	Floor int
}

// Error formats the remaining quota and configured floor.
func (e *RateLimitFloorError) Error() string {
	return fmt.Sprintf("rate limit remaining (%d) is below floor (%d)", e.Remaining, e.Floor)
}

// Is reports whether target matches [ErrRateLimitExceeded].
func (e *RateLimitFloorError) Is(target error) bool {
	return target == ErrRateLimitExceeded
}

// InMemoryFS is an in-memory implementation of fs.FS, fs.ReadDirFS, fs.ReadFileFS, and fs.StatFS.
type InMemoryFS struct {
	files map[string][]byte
	dirs  map[string]map[string]bool
}

// NewInMemoryFS creates a new InMemoryFS from a map of relative file paths to their byte contents.
func NewInMemoryFS(files map[string][]byte) *InMemoryFS {
	m := &InMemoryFS{
		files: make(map[string][]byte, len(files)),
		dirs:  make(map[string]map[string]bool),
	}

	for p, data := range files {
		clean := path.Clean(strings.TrimPrefix(p, "/"))
		if clean == "." || clean == "" {
			continue
		}
		m.files[clean] = data

		// Populate parent directories
		dir := path.Dir(clean)
		base := path.Base(clean)
		for {
			if m.dirs[dir] == nil {
				m.dirs[dir] = make(map[string]bool)
			}
			m.dirs[dir][base] = true
			if dir == "." {
				break
			}
			base = path.Base(dir)
			dir = path.Dir(dir)
		}
	}

	return m
}

// Open opens the named file or directory.
func (m *InMemoryFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	clean := name

	if data, ok := m.files[clean]; ok {
		return &memFile{
			name:   path.Base(clean),
			reader: bytes.NewReader(data),
			size:   int64(len(data)),
		}, nil
	}

	if clean == "." || m.dirs[clean] != nil {
		entries, err := m.ReadDir(clean)
		if err != nil {
			return nil, err
		}
		return &memDir{
			name:    path.Base(clean),
			entries: entries,
		}, nil
	}

	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// ReadDir returns the contents of the directory.
func (m *InMemoryFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	clean := name
	children := m.dirs[clean]
	if children == nil && clean != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}

	var names []string
	for child := range children {
		names = append(names, child)
	}
	sort.Strings(names)

	var entries []fs.DirEntry
	for _, n := range names {
		childPath := path.Join(clean, n)
		if _, isFile := m.files[childPath]; isFile {
			entries = append(entries, &memDirEntry{
				name:  n,
				isDir: false,
				size:  int64(len(m.files[childPath])),
			})
		} else {
			entries = append(entries, &memDirEntry{
				name:  n,
				isDir: true,
			})
		}
	}

	return entries, nil
}

// ReadFile returns the contents of the named file.
func (m *InMemoryFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	clean := name
	data, ok := m.files[clean]
	if !ok {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrNotExist}
	}
	cpy := make([]byte, len(data))
	copy(cpy, data)
	return cpy, nil
}

// Stat returns the FileInfo for the named file or directory.
func (m *InMemoryFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	clean := name
	if data, ok := m.files[clean]; ok {
		return &memFileInfo{
			name: path.Base(clean),
			size: int64(len(data)),
			mode: 0644,
		}, nil
	}
	if clean == "." || m.dirs[clean] != nil {
		return &memFileInfo{
			name: path.Base(clean),
			mode: fs.ModeDir | 0755,
		}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

type memFile struct {
	name   string
	reader *bytes.Reader
	size   int64
}

func (f *memFile) Stat() (fs.FileInfo, error) {
	return &memFileInfo{name: f.name, size: f.size, mode: 0644}, nil
}

func (f *memFile) Read(b []byte) (int, error) {
	return f.reader.Read(b)
}

func (f *memFile) Close() error {
	return nil
}

type memDir struct {
	name    string
	entries []fs.DirEntry
	offset  int
}

func (d *memDir) Stat() (fs.FileInfo, error) {
	return &memFileInfo{name: d.name, mode: fs.ModeDir | 0755}, nil
}

func (d *memDir) Read([]byte) (int, error) {
	return 0, fmt.Errorf("cannot read a directory")
}

func (d *memDir) Close() error {
	return nil
}

func (d *memDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		left := d.entries[d.offset:]
		d.offset = len(d.entries)
		return left, nil
	}

	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}

	end := d.offset + n
	if end > len(d.entries) {
		end = len(d.entries)
	}
	slice := d.entries[d.offset:end]
	d.offset = end
	return slice, nil
}

type memDirEntry struct {
	name  string
	isDir bool
	size  int64
}

func (e *memDirEntry) Name() string      { return e.name }
func (e *memDirEntry) IsDir() bool       { return e.isDir }
func (e *memDirEntry) Type() fs.FileMode { return e.mode().Type() }
func (e *memDirEntry) Info() (fs.FileInfo, error) {
	return &memFileInfo{name: e.name, isDir: e.isDir, size: e.size, mode: e.mode()}, nil
}

func (e *memDirEntry) mode() fs.FileMode {
	if e.isDir {
		return fs.ModeDir | 0755
	}
	return 0644
}

type memFileInfo struct {
	name  string
	isDir bool
	size  int64
	mode  fs.FileMode
}

func (fi *memFileInfo) Name() string       { return fi.name }
func (fi *memFileInfo) Size() int64        { return fi.size }
func (fi *memFileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi *memFileInfo) ModTime() time.Time { return time.Time{} }
func (fi *memFileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi *memFileInfo) Sys() any           { return nil }
