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

package run

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

type localShellSandbox struct{}

func (localShellSandbox) ExecCommand(ctx context.Context, opts tools.ExecCommandOptions) (*tools.ExecCommandResult, error) {
	cmd := exec.CommandContext(ctx, opts.Command[0], opts.Command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, err
		}
		exitCode = exitErr.ExitCode()
	}
	return &tools.ExecCommandResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, nil
}

type recordingSandbox struct {
	cmds     [][]string
	exitCode int
	stderr   string
}

func (s *recordingSandbox) ExecCommand(_ context.Context, opts tools.ExecCommandOptions) (*tools.ExecCommandResult, error) {
	s.cmds = append(s.cmds, opts.Command)
	return &tools.ExecCommandResult{ExitCode: s.exitCode, Stderr: s.stderr}, nil
}

func TestSeedWorkspace_WritesAllFilesOutsideRepoAndIsIdempotent(t *testing.T) {
	wsDir := t.TempDir()
	repoDir := filepath.Join(wsDir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll repo: %v", err)
	}

	if err := seedWorkspaceDir(t.Context(), localShellSandbox{}, wsDir); err != nil {
		t.Fatalf("first seedWorkspaceDir: %v", err)
	}

	for _, f := range workspaceSeedFiles {
		got, err := os.ReadFile(filepath.Join(wsDir, f.name))
		if err != nil {
			t.Fatalf("reading seeded %s: %v", f.name, err)
		}
		if string(got) != f.content {
			t.Errorf("%s content mismatch:\ngot:\n%s\nwant:\n%s", f.name, got, f.content)
		}
		if _, err := os.Stat(filepath.Join(repoDir, f.name)); !os.IsNotExist(err) {
			t.Errorf("%s should not exist inside repo/, stat err = %v", f.name, err)
		}
	}

	const customMemory = "# Memory\n\nCustom lesson preserved across restarts.\n"
	if err := os.WriteFile(filepath.Join(wsDir, "MEMORY.md"), []byte(customMemory), 0o644); err != nil {
		t.Fatalf("WriteFile MEMORY.md: %v", err)
	}
	if err := os.Remove(filepath.Join(wsDir, "PLAN.md")); err != nil {
		t.Fatalf("Remove PLAN.md: %v", err)
	}

	if err := seedWorkspaceDir(t.Context(), localShellSandbox{}, wsDir); err != nil {
		t.Fatalf("second seedWorkspaceDir: %v", err)
	}

	gotMem, err := os.ReadFile(filepath.Join(wsDir, "MEMORY.md"))
	if err != nil {
		t.Fatalf("ReadFile MEMORY.md: %v", err)
	}
	if string(gotMem) != customMemory {
		t.Errorf("existing MEMORY.md was overwritten: got %q, want %q", string(gotMem), customMemory)
	}

	gotPlan, err := os.ReadFile(filepath.Join(wsDir, "PLAN.md"))
	if err != nil {
		t.Fatalf("ReadFile PLAN.md: %v", err)
	}
	if string(gotPlan) != workspacePlanMD {
		t.Errorf("missing PLAN.md was not re-seeded: got %q", string(gotPlan))
	}
}

func TestSeedWorkspace_TargetsWorkspaceRoot(t *testing.T) {
	sb := &recordingSandbox{}
	if err := seedWorkspace(t.Context(), sb); err != nil {
		t.Fatalf("seedWorkspace: %v", err)
	}
	if len(sb.cmds) != 1 {
		t.Fatalf("expected 1 command, got %d", len(sb.cmds))
	}
	args := sb.cmds[0]
	if len(args) != 5+2*len(workspaceSeedFiles) || args[4] != "/workspace" {
		t.Fatalf("unexpected seed command args: %v", args[:min(6, len(args))])
	}
	wantPaths := []string{"/workspace/AGENTS.md", "/workspace/SOUL.md", "/workspace/MEMORY.md", "/workspace/PLAN.md"}
	for i, want := range wantPaths {
		got := args[5+2*i]
		if got != want {
			t.Errorf("seed path[%d] = %q, want %q", i, got, want)
		}
		if strings.HasPrefix(got, "/workspace/repo") {
			t.Errorf("seed path %q must be outside /workspace/repo", got)
		}
	}

	failSB := &recordingSandbox{exitCode: 1, stderr: "permission denied"}
	if err := seedWorkspace(t.Context(), failSB); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("expected error mentioning stderr, got %v", err)
	}
}
