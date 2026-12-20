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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
)

func TestSnapshotFS_Concurrent(t *testing.T) {
	payload := []byte("TAR-HEADER-AND-ARCHIVE-BODY-PAYLOAD")
	mid := len(payload) / 2
	srv := &fakeProcessServer{
		startStdout:    [][]byte{payload[:mid], payload[mid:]},
		startBlockedCh: make(chan struct{}, 2),
		startBlockCh:   make(chan struct{}),
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer cleanup()

	sess := &Session{Name: "test-session", HomeDir: "/home/agent", stateDir: t.TempDir()}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() { errs[i] = sess.SnapshotFS(t.Context(), sb) })
	}

	// Wait until both snapshots stream concurrently.
	<-srv.startBlockedCh
	<-srv.startBlockedCh

	dir, err := sess.getBackupDir()
	if err != nil {
		t.Fatalf("getBackupDir: %v", err)
	}
	inFlight, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(inFlight) != 2 {
		close(srv.startBlockCh)
		wg.Wait()
		t.Fatalf("in-flight temp files = %d, want 2 isolated temporary files", len(inFlight))
	}
	for _, entry := range inFlight {
		if !strings.HasPrefix(entry.Name(), ".backup-") || !strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("unexpected in-flight entry %q, want .backup-*.tmp", entry.Name())
		}
	}

	close(srv.startBlockCh)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("snapshot %d failed: %v", i, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) < 1 || len(entries) > 2 {
		t.Fatalf("backup dir has %d entries, want 1 or 2", len(entries))
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "backup-") || !strings.HasSuffix(name, ".tar.gz") {
			t.Fatalf("unexpected leftover entry %q", name)
		}
		fullPath := filepath.Join(dir, name)
		if got, err := os.ReadFile(fullPath); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("backup %q read = (%q, %v), want %q", name, got, err, payload)
		}
		if info, err := os.Stat(fullPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("backup %q stat = (%v, %v), want perm 0600", name, info, err)
		}
	}
}

func TestSnapshotFS_FailureCleansUpTempFile(t *testing.T) {
	tests := []struct {
		name      string
		srv       *fakeProcessServer
		cancelCtx bool
		wantErr   string
		wantIs    error
	}{
		{
			name:    "non-zero tar exit",
			srv:     &fakeProcessServer{startStdout: [][]byte{[]byte("partial")}, startStderr: [][]byte{[]byte("tar: read error")}, startExit: 2},
			wantErr: "exit code 2",
		},
		{
			name:    "stream error",
			srv:     &fakeProcessServer{startStdout: [][]byte{[]byte("partial")}, startStreamErr: status.Error(codes.Internal, "stream broken")},
			wantErr: "stream broken",
		},
		{
			name:      "canceled context",
			srv:       &fakeProcessServer{startStdout: [][]byte{[]byte("partial")}, startBlockedCh: make(chan struct{}, 1), startBlockCh: make(chan struct{})},
			cancelCtx: true,
			wantIs:    context.Canceled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sb, cleanup := setupTestProcessClient(t, tc.srv, nil, "")
			defer cleanup()
			sess := &Session{Name: "test-session", HomeDir: "/home/agent", stateDir: t.TempDir()}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- sess.SnapshotFS(ctx, sb) }()
			if tc.cancelCtx {
				<-tc.srv.startBlockedCh
				cancel()
			}

			err := <-errCh
			if err == nil {
				t.Fatal("SnapshotFS() error = nil, want error")
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("SnapshotFS() error = %q, want substring %q", err, tc.wantErr)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("SnapshotFS() error = %v, want errors.Is(%v)", err, tc.wantIs)
			}

			dir, err := sess.getBackupDir()
			if err != nil {
				t.Fatalf("getBackupDir: %v", err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("ReadDir(%s) = (%v, %v), want empty dir after failure", dir, entries, err)
			}
		})
	}
}

func TestSnapshotFS_NoDoubleCloseLog(t *testing.T) {
	var logMu sync.Mutex
	var logs []string
	logger := funcr.New(func(prefix, args string) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, prefix+" "+args)
	}, funcr.Options{Verbosity: 2})

	payload := []byte("TAR-ARCHIVE-STREAM")
	sb, cleanup := setupTestProcessClient(t, &fakeProcessServer{startStdout: [][]byte{payload}}, nil, "")
	defer cleanup()
	sess := &Session{Name: "test-session", HomeDir: "/home/agent", stateDir: t.TempDir()}

	if err := sess.SnapshotFS(scoped.WithLog(t.Context(), logger), sb); err != nil {
		t.Fatalf("SnapshotFS: %v", err)
	}
	latest, err := sess.FindLatestBackup()
	if err != nil {
		t.Fatalf("FindLatestBackup: %v", err)
	}
	if got, err := os.ReadFile(latest); err != nil || !bytes.Equal(got, payload) {
		t.Errorf("ReadFile(%s) = (%q, %v), want %q", latest, got, err, payload)
	}

	logMu.Lock()
	defer logMu.Unlock()
	for _, line := range logs {
		if strings.Contains(line, "failed to close temporary backup file") {
			t.Errorf("unexpected double-close log line: %s", line)
		}
	}
}
