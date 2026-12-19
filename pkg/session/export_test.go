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
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
	processv1 "sigs.k8s.io/agent-sandbox/packages/sandboxd/spec/process/v1"
)

type cmdResult struct {
	exitCode int32
	stdout   string
	stderr   string
}

type scriptedProcessServer struct {
	processv1.UnimplementedProcessServiceServer
	mu sync.Mutex

	commands      map[string]cmdResult
	startStdout   []byte
	startExitCode int32
	stdinCh       chan struct{}
	capturedStdin []byte
	lastCall      string
	calls         []string
}

func (s *scriptedProcessServer) Execute(_ context.Context, req *processv1.ExecuteRequest) (*processv1.ExecuteResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.Join(req.GetConfig().GetCommand(), " ")
	s.lastCall = key
	s.calls = append(s.calls, key)
	res, ok := s.commands[key]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "unhandled command: %s", key)
	}
	return &processv1.ExecuteResponse{ExitCode: res.exitCode, Stdout: []byte(res.stdout), Stderr: []byte(res.stderr)}, nil
}

func (s *scriptedProcessServer) Start(req *processv1.StartRequest, stream processv1.ProcessService_StartServer) error {
	s.mu.Lock()
	s.lastCall = strings.Join(req.GetConfig().GetCommand(), " ")
	ch, stdout, code := s.stdinCh, s.startStdout, s.startExitCode
	s.mu.Unlock()

	if err := stream.Send(&processv1.StartResponse{Event: &processv1.StartResponse_Init{Init: &processv1.InitEvent{ProcessId: 1}}}); err != nil {
		return err
	}
	if ch != nil {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
		}
	}
	if len(stdout) > 0 {
		if err := stream.Send(&processv1.StartResponse{Event: &processv1.StartResponse_Stdout{Stdout: stdout}}); err != nil {
			return err
		}
	}
	return stream.Send(&processv1.StartResponse{Event: &processv1.StartResponse_Exit{Exit: &processv1.ExitEvent{ExitCode: code}}})
}

func (s *scriptedProcessServer) WriteStdin(_ context.Context, req *processv1.WriteStdinRequest) (*processv1.WriteStdinResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capturedStdin = append(s.capturedStdin, req.GetInput()...)
	if s.stdinCh != nil {
		select {
		case <-s.stdinCh:
		default:
			close(s.stdinCh)
		}
	}
	return &processv1.WriteStdinResponse{}, nil
}

func (s *scriptedProcessServer) CapturedStdin() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.capturedStdin)
}

func setupScriptedSandbox(t *testing.T, srv *scriptedProcessServer) (*Sandbox, func()) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	processv1.RegisterProcessServiceServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	sb := &Sandbox{grpcConn: conn, processClient: processv1.NewProcessServiceClient(conn)}
	return sb, func() { _ = sb.Close(); grpcServer.Stop(); _ = lis.Close() }
}

func TestExportCommits(t *testing.T) {
	const (
		base = "1234567890abcdef1234567890abcdef12345678"
		tip  = "abcdef1234567890abcdef1234567890abcdef12"
	)

	tests := []struct {
		name        string
		opts        ExportOptions
		commands    map[string]cmdResult
		startStdout []byte
		startExit   int32
		wantErr     error
		errSub      string
		wantTip     string
		wantPack    []byte
		checkStdin  string
	}{
		{
			name: "success without pending changes",
			opts: ExportOptions{Base: base},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "pkg/session/export.go\x00"},
				"git -C /workspace/repo rev-parse --verify HEAD^{commit}":                                        {stdout: tip + "\n"},
				"git -C /workspace/repo --no-replace-objects rev-list --objects " + base + "..HEAD":              {stdout: "obj1\nobj2\n"},
				"git -C /workspace/repo pack-objects --stdout --no-thin -q":                                      {},
			},
			startStdout: []byte("PACK-STREAM"),
			wantTip:     tip,
			wantPack:    []byte("PACK-STREAM"),
			checkStdin:  "obj1\nobj2\n",
		},
		{
			name: "pending changes return ErrUncommittedChanges",
			opts: ExportOptions{RepoDir: "/custom", Base: base},
			commands: map[string]cmdResult{
				"git -C /custom status --porcelain=v2 -z --untracked-files=all": {stdout: "? file.go\x00"},
			},
			wantErr: ErrUncommittedChanges,
		},
		{
			name: "empty diff returns ErrNoChanges",
			opts: ExportOptions{Base: base},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {},
			},
			wantErr: ErrNoChanges,
		},
		{
			name: "goals changes return ErrGoalsChanged",
			opts: ExportOptions{Base: base},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "main.go\x00.goals/goal.md\x00"},
			},
			wantErr: ErrGoalsChanged,
		},
		{
			name: "allowGoalEdits allows editing other top-level .goals/*.md files",
			opts: ExportOptions{Base: base, AllowGoalEdits: true, GoalName: "meta"},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: ".goals/other.md\x00.goals/new-goal.md\x00"},
				"git -C /workspace/repo rev-parse --verify HEAD^{commit}":                                        {stdout: tip + "\n"},
				"git -C /workspace/repo --no-replace-objects rev-list --objects " + base + "..HEAD":              {stdout: "obj1\n"},
				"git -C /workspace/repo pack-objects --stdout --no-thin -q":                                      {},
			},
			startStdout: []byte("PACK-STREAM"),
			wantTip:     tip,
			wantPack:    []byte("PACK-STREAM"),
		},
		{
			name: "allowGoalEdits refuses editing running goal's own file",
			opts: ExportOptions{Base: base, AllowGoalEdits: true, GoalName: "meta"},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: ".goals/other.md\x00.goals/meta.md\x00"},
			},
			wantErr: ErrGoalsChanged,
		},
		{
			name: "allowGoalEdits refuses nested or non-markdown files under .goals/",
			opts: ExportOptions{Base: base, AllowGoalEdits: true, GoalName: "meta"},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: ".goals/sub/other.md\x00"},
			},
			wantErr: ErrGoalsChanged,
		},
		{
			name: "allowGoalEdits without GoalName fails closed",
			opts: ExportOptions{Base: base, AllowGoalEdits: true},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: ".goals/other.md\x00"},
			},
			wantErr: ErrGoalsChanged,
		},
		{
			name: "expected author matches",
			opts: ExportOptions{Base: base, ExpectedAuthor: "Bot <bot@example.com>"},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "pkg/session/export.go\x00"},
				"git -C /workspace/repo --no-replace-objects log --format=%H%x09%ae%x09%ce " + base + "..HEAD":   {stdout: tip + "\tbot@example.com\tbot@example.com\n"},
				"git -C /workspace/repo rev-parse --verify HEAD^{commit}":                                        {stdout: tip + "\n"},
				"git -C /workspace/repo --no-replace-objects rev-list --objects " + base + "..HEAD":              {stdout: "obj1\n"},
				"git -C /workspace/repo pack-objects --stdout --no-thin -q":                                      {},
			},
			startStdout: []byte("PACK-STREAM"),
			wantTip:     tip,
			wantPack:    []byte("PACK-STREAM"),
		},
		{
			name: "mismatched commit author returns ErrAuthorMismatch",
			opts: ExportOptions{Base: base, ExpectedAuthor: "Bot <bot@example.com>"},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "main.go\x00"},
				"git -C /workspace/repo --no-replace-objects log --format=%H%x09%ae%x09%ce " + base + "..HEAD":   {stdout: tip + "\tagent@gke-labs.com\tagent@gke-labs.com\n"},
			},
			wantErr: ErrAuthorMismatch,
		},
		{
			name:   "invalid base SHA rejected up front",
			opts:   ExportOptions{Base: "invalid;injection"},
			errSub: "invalid base commit SHA",
		},
		{
			name: "invalid tip SHA rejected before writing packfile",
			opts: ExportOptions{Base: base},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "file.txt\x00"},
				"git -C /workspace/repo rev-parse --verify HEAD^{commit}":                                        {stdout: "../../escape\n"},
			},
			errSub: "invalid tip commit SHA",
		},
		{
			name: "pack-objects failure cleans up temp file",
			opts: ExportOptions{Base: base},
			commands: map[string]cmdResult{
				"git -C /workspace/repo status --porcelain=v2 -z --untracked-files=all":                          {},
				"git -C /workspace/repo --no-replace-objects diff --no-renames --name-only -z " + base + " HEAD": {stdout: "file.txt\x00"},
				"git -C /workspace/repo rev-parse --verify HEAD^{commit}":                                        {stdout: tip + "\n"},
				"git -C /workspace/repo --no-replace-objects rev-list --objects " + base + "..HEAD":              {stdout: "obj\n"},
				"git -C /workspace/repo pack-objects --stdout --no-thin -q":                                      {},
			},
			startExit: 128,
			errSub:    "packfile generation failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &scriptedProcessServer{
				commands:      tc.commands,
				startStdout:   tc.startStdout,
				startExitCode: tc.startExit,
			}
			if tc.checkStdin != "" {
				srv.stdinCh = make(chan struct{})
			}
			sb, cleanup := setupScriptedSandbox(t, srv)
			defer cleanup()

			destDir := t.TempDir()
			opts := tc.opts
			if opts.DestDir == "" {
				opts.DestDir = destDir
			}

			res, err := sb.ExportCommits(t.Context(), opts)
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.errSub != "" && (err == nil || !strings.Contains(err.Error(), tc.errSub)) {
				t.Fatalf("err = %v, want substring %q", err, tc.errSub)
			}
			if tc.wantErr == nil && tc.errSub == "" {
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if res.Tip != tc.wantTip {
					t.Errorf("res.Tip = %q, want %q", res.Tip, tc.wantTip)
				}
				data, err := os.ReadFile(res.PackfilePath)
				if err != nil {
					t.Fatalf("failed to read packfile: %v", err)
				}
				if !bytes.Equal(data, tc.wantPack) {
					t.Errorf("packfile data = %q, want %q", data, tc.wantPack)
				}
				entries, err := os.ReadDir(opts.DestDir)
				if err != nil {
					t.Fatalf("ReadDir(%s): %v", opts.DestDir, err)
				}
				if len(entries) != 1 || entries[0].Name() != filepath.Base(res.PackfilePath) {
					t.Errorf("DestDir entries = %v, want only %q", entries, filepath.Base(res.PackfilePath))
				}
			}
			if tc.errSub != "" {
				entries, err := os.ReadDir(opts.DestDir)
				if err != nil && !os.IsNotExist(err) {
					t.Fatalf("ReadDir(%s): %v", opts.DestDir, err)
				}
				if len(entries) != 0 {
					t.Errorf("DestDir has %d leftover entries despite error", len(entries))
				}
			}
			if tc.checkStdin != "" && srv.CapturedStdin() != tc.checkStdin {
				t.Errorf("stdin = %q, want %q", srv.CapturedStdin(), tc.checkStdin)
			}
		})
	}
}

type localGitSandbox struct{}

func (localGitSandbox) ExecCommand(ctx context.Context, opts tools.ExecCommandOptions) (*tools.ExecCommandResult, error) {
	cmd := exec.CommandContext(ctx, opts.Command[0], opts.Command[1:]...)
	cmd.Stdin = opts.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if opts.Stdout != nil {
		cmd.Stdout = opts.Stdout
	}
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	}
	exitCode := 0
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, err
		}
		exitCode = exitErr.ExitCode()
	}
	return &tools.ExecCommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exitCode}, nil
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.name", "Bot")
	runGit(t, dir, "config", "user.email", "bot@example.com")
	if err := os.MkdirAll(filepath.Join(dir, ".goals"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".goals", "goal.md"), []byte("original goal\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-qm", "base")
	return dir, runGit(t, dir, "rev-parse", "HEAD")
}

func TestExportCommits_RealGitSecurity(t *testing.T) {
	t.Run("rename out of .goals rejected when allowGoalEdits is false", func(t *testing.T) {
		dir, base := initTestRepo(t)
		runGit(t, dir, "mv", ".goals/goal.md", "moved.md")
		runGit(t, dir, "commit", "-qm", "move goal")
		_, err := ExportCommits(t.Context(), localGitSandbox{}, ExportOptions{RepoDir: dir, Base: base, DestDir: t.TempDir()})
		if !errors.Is(err, ErrGoalsChanged) {
			t.Fatalf("err = %v, want %v", err, ErrGoalsChanged)
		}
	})

	t.Run("git replace cannot hide .goals edits", func(t *testing.T) {
		dir, base := initTestRepo(t)
		if err := os.WriteFile(filepath.Join(dir, ".goals", "goal.md"), []byte("tampered\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// edit\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-qm", "tamper")
		tip := runGit(t, dir, "rev-parse", "HEAD")

		runGit(t, dir, "checkout", "-q", "--orphan", "fake-base")
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-qm", "fake base")
		fakeBase := runGit(t, dir, "rev-parse", "HEAD")
		runGit(t, dir, "checkout", "-q", tip)
		runGit(t, dir, "replace", base, fakeBase)

		_, err := ExportCommits(t.Context(), localGitSandbox{}, ExportOptions{RepoDir: dir, Base: base, DestDir: t.TempDir()})
		if !errors.Is(err, ErrGoalsChanged) {
			t.Fatalf("err = %v, want %v", err, ErrGoalsChanged)
		}
	})

	t.Run("git replace cannot spoof commit author email", func(t *testing.T) {
		dir, base := initTestRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// edit\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "main.go")
		runGit(t, dir, "-c", "user.email=untrusted@example.com", "commit", "-qm", "untrusted")
		tip := runGit(t, dir, "rev-parse", "HEAD")

		runGit(t, dir, "checkout", "-q", "--orphan", "fake-tip")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "-c", "user.email=bot@example.com", "commit", "-qm", "spoofed")
		fakeTip := runGit(t, dir, "rev-parse", "HEAD")
		runGit(t, dir, "checkout", "-q", tip)
		runGit(t, dir, "replace", tip, fakeTip)

		_, err := ExportCommits(t.Context(), localGitSandbox{}, ExportOptions{
			RepoDir: dir, Base: base, DestDir: t.TempDir(), ExpectedAuthor: "Bot <bot@example.com>",
		})
		if !errors.Is(err, ErrAuthorMismatch) {
			t.Fatalf("err = %v, want %v", err, ErrAuthorMismatch)
		}
	})

	t.Run("valid commit exports packfile and creates DestDir with 0700", func(t *testing.T) {
		dir, base := initTestRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// valid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "main.go")
		runGit(t, dir, "commit", "-qm", "valid")
		wantTip := runGit(t, dir, "rev-parse", "HEAD")

		destDir := filepath.Join(t.TempDir(), "export-out")
		res, err := ExportCommits(t.Context(), localGitSandbox{}, ExportOptions{
			RepoDir: dir, Base: base, DestDir: destDir, ExpectedAuthor: "Bot <bot@example.com>",
		})
		if err != nil {
			t.Fatalf("unexpected err = %v", err)
		}
		if res.Tip != wantTip {
			t.Errorf("res.Tip = %q, want %q", res.Tip, wantTip)
		}
		if info, err := os.Stat(destDir); err != nil {
			t.Fatalf("Stat(destDir): %v", err)
		} else if info.Mode().Perm() != 0700 {
			t.Errorf("destDir perm = %o, want 0700", info.Mode().Perm())
		}
		if info, err := os.Stat(res.PackfilePath); err != nil || info.Size() == 0 {
			t.Errorf("packfile stat = (%v, %v), want non-empty file", info, err)
		}
	})
}

type barrierExportSandbox struct {
	tip         string
	packPayload []byte
	started     chan struct{}
	release     chan struct{}
}

func (s *barrierExportSandbox) ExecCommand(ctx context.Context, opts tools.ExecCommandOptions) (*tools.ExecCommandResult, error) {
	cmd := strings.Join(opts.Command, " ")
	switch {
	case strings.Contains(cmd, " status "):
		return &tools.ExecCommandResult{}, nil
	case strings.Contains(cmd, " diff "):
		return &tools.ExecCommandResult{Stdout: "pkg/session/export.go\x00"}, nil
	case strings.Contains(cmd, " rev-parse "):
		return &tools.ExecCommandResult{Stdout: s.tip + "\n"}, nil
	case strings.Contains(cmd, " rev-list "):
		return &tools.ExecCommandResult{Stdout: "obj1\n"}, nil
	case strings.Contains(cmd, " pack-objects "):
		mid := len(s.packPayload) / 2
		if _, err := opts.Stdout.Write(s.packPayload[:mid]); err != nil {
			return nil, err
		}
		if s.started != nil {
			s.started <- struct{}{}
		}
		if s.release != nil {
			select {
			case <-s.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if _, err := opts.Stdout.Write(s.packPayload[mid:]); err != nil {
			return nil, err
		}
		return &tools.ExecCommandResult{}, nil
	default:
		return nil, errors.New("unexpected command: " + cmd)
	}
}

func TestExportCommits_ConcurrentSameTip(t *testing.T) {
	const (
		base = "1234567890abcdef1234567890abcdef12345678"
		tip  = "abcdef1234567890abcdef1234567890abcdef12"
	)
	payload := []byte("PACK-HEADER-AND-OBJECTS-BODY-PAYLOAD")
	sb := &barrierExportSandbox{
		tip:         tip,
		packPayload: payload,
		started:     make(chan struct{}, 2),
		release:     make(chan struct{}),
	}
	destDir := t.TempDir()

	var wg sync.WaitGroup
	errs := make([]error, 2)
	results := make([]*ExportResult, 2)
	for i := range 2 {
		wg.Go(func() {
			results[i], errs[i] = ExportCommits(t.Context(), sb, ExportOptions{Base: base, DestDir: destDir})
		})
	}

	// Wait until both exports stream pack-objects concurrently.
	<-sb.started
	<-sb.started
	close(sb.release)
	wg.Wait()

	wantPath := filepath.Join(destDir, "pack-"+tip+".pack")
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("export %d failed: %v", i, errs[i])
		}
		if results[i].Tip != tip || results[i].PackfilePath != wantPath {
			t.Fatalf("export %d result = %+v, want tip=%q path=%q", i, results[i], tip, wantPath)
		}
	}

	got, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", wantPath, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("packfile content = %q, want %q", got, payload)
	}
	if info, err := os.Stat(wantPath); err != nil {
		t.Fatalf("Stat(%s): %v", wantPath, err)
	} else if info.Mode().Perm() != 0600 {
		t.Errorf("packfile perm = %o, want 0600", info.Mode().Perm())
	}
	if entries, err := os.ReadDir(destDir); err != nil {
		t.Fatalf("ReadDir(%s): %v", destDir, err)
	} else if len(entries) != 1 || entries[0].Name() != filepath.Base(wantPath) {
		t.Errorf("DestDir entries = %v, want only %q", entries, filepath.Base(wantPath))
	}
}

func TestExportCommits_NoDoubleCloseLog(t *testing.T) {
	const (
		base = "1234567890abcdef1234567890abcdef12345678"
		tip  = "abcdef1234567890abcdef1234567890abcdef12"
	)

	var logMu sync.Mutex
	var logs []string
	logger := funcr.New(func(prefix, args string) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, prefix+" "+args)
	}, funcr.Options{Verbosity: 2})

	sb := &barrierExportSandbox{tip: tip, packPayload: []byte("PACK-STREAM")}
	ctx := scoped.WithLog(t.Context(), logger)
	if _, err := ExportCommits(ctx, sb, ExportOptions{Base: base, DestDir: t.TempDir()}); err != nil {
		t.Fatalf("ExportCommits: %v", err)
	}

	logMu.Lock()
	defer logMu.Unlock()
	for _, line := range logs {
		if strings.Contains(line, "failed to close temporary packfile") {
			t.Errorf("unexpected double-close log line: %s", line)
		}
	}
}
