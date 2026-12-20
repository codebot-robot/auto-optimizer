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
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
	processv1 "sigs.k8s.io/agent-sandbox/packages/sandboxd/spec/process/v1"
)

type fakeProcessServer struct {
	processv1.UnimplementedProcessServiceServer
	mu sync.Mutex

	executeCalls []*processv1.ExecuteRequest
	startCalls   []*processv1.StartRequest
	stdinCalls   []*processv1.WriteStdinRequest
	signalCalls  []*processv1.SendSignalRequest

	executeResp *processv1.ExecuteResponse
	executeErr  error

	startPID        int32
	startStdout     [][]byte
	startStderr     [][]byte
	startExit       int32
	startErr        error
	startStreamErr  error
	startedCh       chan struct{}
	startBlockedCh  chan struct{}
	startBlockCh    chan struct{}
	startReturnedCh chan struct{}
	stdinReceivedCh chan struct{}
	stdinStartedCh  chan struct{}
	stdinCanceledCh chan struct{}
	signalStartedCh chan struct{}
	signalReleaseCh chan struct{}
	signalDoneCh    chan struct{}

	capturedMD metadata.MD
}

func (f *fakeProcessServer) closeCh(ch chan struct{}) {
	if ch == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (f *fakeProcessServer) Execute(ctx context.Context, req *processv1.ExecuteRequest) (*processv1.ExecuteResponse, error) {
	f.mu.Lock()
	f.executeCalls = append(f.executeCalls, req)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		f.capturedMD = md
	}
	resp, err := f.executeResp, f.executeErr
	f.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return &processv1.ExecuteResponse{
		ExitCode: 0,
		Stdout:   []byte("default execute stdout\n"),
		Stderr:   nil,
	}, nil
}

func (f *fakeProcessServer) Start(req *processv1.StartRequest, stream processv1.ProcessService_StartServer) error {
	f.mu.Lock()
	f.startCalls = append(f.startCalls, req)
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		f.capturedMD = md
	}
	if f.startErr != nil {
		err := f.startErr
		f.mu.Unlock()
		return err
	}
	pid := f.startPID
	if pid == 0 {
		pid = 1234
	}
	stdoutChunks := f.startStdout
	stderrChunks := f.startStderr
	exitCode := f.startExit
	streamErr := f.startStreamErr
	blockedCh := f.startBlockedCh
	blockCh := f.startBlockCh
	returnedCh := f.startReturnedCh
	stdinCh := f.stdinReceivedCh
	f.mu.Unlock()

	defer f.closeCh(returnedCh)

	// 1. Send InitEvent
	if err := stream.Send(&processv1.StartResponse{
		Event: &processv1.StartResponse_Init{
			Init: &processv1.InitEvent{ProcessId: pid},
		},
	}); err != nil {
		return err
	}

	// 2. Stream stdout chunks
	for _, chunk := range stdoutChunks {
		if err := stream.Send(&processv1.StartResponse{
			Event: &processv1.StartResponse_Stdout{Stdout: chunk},
		}); err != nil {
			return err
		}
	}

	// 3. Stream stderr chunks
	for _, chunk := range stderrChunks {
		if err := stream.Send(&processv1.StartResponse{
			Event: &processv1.StartResponse_Stderr{Stderr: chunk},
		}); err != nil {
			return err
		}
	}

	if streamErr != nil {
		return streamErr
	}

	if stdinCh != nil {
		select {
		case <-stdinCh:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	if blockCh != nil {
		if blockedCh != nil {
			blockedCh <- struct{}{}
		}
		select {
		case <-blockCh:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}

	// 4. Send ExitEvent
	return stream.Send(&processv1.StartResponse{
		Event: &processv1.StartResponse_Exit{
			Exit: &processv1.ExitEvent{ExitCode: exitCode},
		},
	})
}

func (f *fakeProcessServer) WriteStdin(ctx context.Context, req *processv1.WriteStdinRequest) (*processv1.WriteStdinResponse, error) {
	f.mu.Lock()
	f.stdinCalls = append(f.stdinCalls, req)
	receivedCh, startedCh, canceledCh := f.stdinReceivedCh, f.stdinStartedCh, f.stdinCanceledCh
	f.mu.Unlock()

	f.closeCh(startedCh)
	if canceledCh != nil {
		<-ctx.Done()
		f.closeCh(canceledCh)
		return nil, ctx.Err()
	}
	f.closeCh(receivedCh)
	return &processv1.WriteStdinResponse{}, nil
}

func (f *fakeProcessServer) SendSignal(ctx context.Context, req *processv1.SendSignalRequest) (*processv1.SendSignalResponse, error) {
	f.mu.Lock()
	f.signalCalls = append(f.signalCalls, req)
	blockCh, startedCh, releaseCh, doneCh := f.startBlockCh, f.signalStartedCh, f.signalReleaseCh, f.signalDoneCh
	f.mu.Unlock()

	f.closeCh(startedCh)
	f.closeCh(blockCh)
	if releaseCh != nil {
		select {
		case <-releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.closeCh(doneCh)
	return &processv1.SendSignalResponse{}, nil
}

type initTrackingStream struct {
	grpc.ClientStream
	srv *fakeProcessServer
}

func (s *initTrackingStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err == nil {
		if resp, ok := m.(*processv1.StartResponse); ok && resp.GetInit() != nil {
			if s.srv.startedCh != nil {
				select {
				case <-s.srv.startedCh:
				default:
					close(s.srv.startedCh)
				}
			}
		}
	}
	return err
}

func setupTestProcessClient(t *testing.T, srv *fakeProcessServer, key ed25519.PrivateKey, aud string) (*Sandbox, func()) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	processv1.RegisterProcessServiceServer(grpcServer, srv)

	go func() {
		_ = grpcServer.Serve(lis)
	}()

	var dialOpts []grpc.DialOption
	dialOpts = append(dialOpts,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, callOpts ...grpc.CallOption) (grpc.ClientStream, error) {
			cs, err := streamer(ctx, desc, cc, method, callOpts...)
			if err != nil {
				return nil, err
			}
			return &initTrackingStream{ClientStream: cs, srv: srv}, nil
		}),
	)
	if len(key) > 0 {
		dialOpts = append(dialOpts,
			grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, callOpts ...grpc.CallOption) error {
				token, err := MintSandboxToken(key, aud, 5*time.Minute)
				if err != nil {
					return err
				}
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
				return invoker(ctx, method, req, reply, cc, callOpts...)
			}),
			grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, callOpts ...grpc.CallOption) (grpc.ClientStream, error) {
				token, err := MintSandboxToken(key, aud, 5*time.Minute)
				if err != nil {
					return nil, err
				}
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
				return streamer(ctx, desc, cc, method, callOpts...)
			}),
		)
	}

	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	sb := &Sandbox{
		signingKey:    key,
		audience:      aud,
		grpcConn:      conn,
		processClient: processv1.NewProcessServiceClient(conn),
	}

	cleanup := func() {
		_ = sb.Close()
		grpcServer.Stop()
		_ = lis.Close()
	}

	return sb, cleanup
}

func TestExecCommand_Execute_ShortCommand(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	aud := "ao-sandboxes/test-session-short"

	srv := &fakeProcessServer{
		executeResp: &processv1.ExecuteResponse{
			ExitCode: 0,
			Stdout:   []byte("Linux test 6.6\n"),
			Stderr:   nil,
		},
	}
	sb, cleanup := setupTestProcessClient(t, srv, priv, aud)
	defer cleanup()

	ctx := t.Context()
	opts := tools.ExecCommandOptions{
		Command: []string{"uname", "-a"},
	}

	res, err := sb.ExecCommand(ctx, opts)
	if err != nil {
		t.Fatalf("ExecCommand() error = %v, want nil", err)
	}

	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if res.Stdout != "Linux test 6.6\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "Linux test 6.6\n")
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.executeCalls) != 1 {
		t.Fatalf("Execute calls = %d, want 1", len(srv.executeCalls))
	}
	if diff := cmp.Diff([]string{"uname", "-a"}, srv.executeCalls[0].GetConfig().GetCommand()); diff != "" {
		t.Errorf("Execute command mismatch (-want +got):\n%s", diff)
	}
	// Verify bearer token was sent in authorization metadata header and verifies with public key
	authHeader := srv.capturedMD.Get("authorization")
	if len(authHeader) == 0 {
		t.Fatal("missing authorization header")
	}
	rawToken := strings.TrimPrefix(authHeader[0], "Bearer ")
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		t.Fatalf("unexpected token format: %s", rawToken)
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var payload SignedTokenPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Aud != aud {
		t.Errorf("payload.Aud = %q, want %q", payload.Aud, aud)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !ed25519.Verify(pub, payloadBytes, sigBytes) {
		t.Error("signature verification failed")
	}
}

func TestExecCommand_Execute_NonZeroExit(t *testing.T) {
	srv := &fakeProcessServer{
		executeResp: &processv1.ExecuteResponse{
			ExitCode: 42,
			Stdout:   []byte("failed job\n"),
			Stderr:   []byte("exit status 42\n"),
		},
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer cleanup()

	res, err := sb.ExecCommand(t.Context(), tools.ExecCommandOptions{
		Command: []string{"sh", "-c", "exit 42"},
	})
	if err != nil {
		t.Fatalf("ExecCommand() returned unexpected error for non-zero exit: %v", err)
	}
	if res.ExitCode != 42 {
		t.Errorf("ExitCode = %d, want 42", res.ExitCode)
	}
	if res.Stdout != "failed job\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "failed job\n")
	}
	if res.Stderr != "exit status 42\n" {
		t.Errorf("Stderr = %q, want %q", res.Stderr, "exit status 42\n")
	}
}

func TestExecCommand_Start_StreamedOutput(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	aud := "ao-sandboxes/test-session-stream"

	srv := &fakeProcessServer{
		startPID: 4321,
		startStdout: [][]byte{
			[]byte("chunk1-"),
			[]byte("chunk2\n"),
		},
		startStderr: [][]byte{
			[]byte("warn: stderr output\n"),
		},
		startExit: 0,
	}
	sb, cleanup := setupTestProcessClient(t, srv, priv, aud)
	defer cleanup()

	var stdoutBuf, stderrBuf bytes.Buffer
	opts := tools.ExecCommandOptions{
		Command: []string{"bash", "-c", "echo chunk1 && echo chunk2"},
		Stdout:  &stdoutBuf,
		Stderr:  &stderrBuf,
	}

	res, err := sb.ExecCommand(t.Context(), opts)
	if err != nil {
		t.Fatalf("ExecCommand() error = %v, want nil", err)
	}

	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if stdoutBuf.String() != "chunk1-chunk2\n" {
		t.Errorf("Streamed Stdout = %q, want %q", stdoutBuf.String(), "chunk1-chunk2\n")
	}
	if stderrBuf.String() != "warn: stderr output\n" {
		t.Errorf("Streamed Stderr = %q, want %q", stderrBuf.String(), "warn: stderr output\n")
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.startCalls) != 1 {
		t.Fatalf("Start calls = %d, want 1", len(srv.startCalls))
	}
	authHeader := srv.capturedMD.Get("authorization")
	if len(authHeader) == 0 {
		t.Fatal("missing authorization header")
	}
	rawToken := strings.TrimPrefix(authHeader[0], "Bearer ")
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		t.Fatalf("unexpected token format: %s", rawToken)
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var payload SignedTokenPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Aud != aud {
		t.Errorf("payload.Aud = %q, want %q", payload.Aud, aud)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !ed25519.Verify(pub, payloadBytes, sigBytes) {
		t.Error("signature verification failed")
	}
}

func TestExecCommand_Start_WithStdin(t *testing.T) {
	srv := &fakeProcessServer{
		startPID: 5555,
		startStdout: [][]byte{
			[]byte("received stdin\n"),
		},
		startExit:       0,
		stdinReceivedCh: make(chan struct{}),
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer cleanup()

	stdinData := strings.NewReader("hello from stdin")
	opts := tools.ExecCommandOptions{
		Command: []string{"cat"},
		Stdin:   stdinData,
	}

	res, err := sb.ExecCommand(t.Context(), opts)
	if err != nil {
		t.Fatalf("ExecCommand() error = %v, want nil", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if res.Stdout != "received stdin\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "received stdin\n")
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.stdinCalls) == 0 {
		t.Errorf("expected WriteStdin calls, got 0")
	}
}

func waitCh(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestExecCommand_Start_ContextCancellationDeliversSignal(t *testing.T) {
	srv := &fakeProcessServer{
		startPID:        9999,
		startedCh:       make(chan struct{}),
		startBlockCh:    make(chan struct{}),
		startReturnedCh: make(chan struct{}),
		signalStartedCh: make(chan struct{}),
		signalReleaseCh: make(chan struct{}),
		signalDoneCh:    make(chan struct{}),
		startExit:       137, // SIGKILL
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer func() {
		srv.closeCh(srv.signalReleaseCh)
		cleanup()
	}()

	ctx, cancel := context.WithCancel(t.Context())

	errCh := make(chan error, 1)
	go func() {
		_, err := sb.ExecCommand(ctx, tools.ExecCommandOptions{
			Command: []string{"sleep", "999"},
			Stream:  true,
		})
		errCh <- err
	}()

	waitCh(t, srv.startedCh, "process to start")
	cancel()
	waitCh(t, srv.signalStartedCh, "SendSignal to start")
	waitCh(t, srv.startReturnedCh, "Start stream to end")

	select {
	case err := <-errCh:
		t.Fatalf("ExecCommand returned %v before SendSignal finished", err)
	default:
	}

	srv.closeCh(srv.signalReleaseCh)
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ExecCommand() error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExecCommand to abort on cancellation")
	}

	select {
	case <-srv.signalDoneCh:
	default:
		t.Fatal("SendSignal did not finish before ExecCommand returned")
	}

	srv.mu.Lock()
	signalCalls := append([]*processv1.SendSignalRequest(nil), srv.signalCalls...)
	srv.mu.Unlock()
	if len(signalCalls) != 1 || signalCalls[0].GetProcessId() != 9999 || signalCalls[0].GetSignal() != processv1.Signal_SIGNAL_SIGKILL {
		t.Fatalf("signalCalls = %v, want single SIGKILL for PID 9999", signalCalls)
	}
}

func TestExecCommand_Start_CancelAfterNormalExitDoesNotSignal(t *testing.T) {
	srv := &fakeProcessServer{
		startPID:    8888,
		startStdout: [][]byte{[]byte("ok\n")},
		startExit:   0,
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer cleanup()

	for i := range 50 {
		ctx, cancel := context.WithCancel(t.Context())
		res, err := sb.ExecCommand(ctx, tools.ExecCommandOptions{
			Command: []string{"echo", "ok"},
			Stream:  true,
		})
		cancel()
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("iteration %d: ExecCommand() = (%+v, %v), want exit 0", i, res, err)
		}
	}

	if _, err := sb.ExecCommand(t.Context(), tools.ExecCommandOptions{Command: []string{"true"}}); err != nil {
		t.Fatalf("barrier ExecCommand() error = %v", err)
	}

	srv.mu.Lock()
	signalCalls := len(srv.signalCalls)
	srv.mu.Unlock()
	if signalCalls != 0 {
		t.Errorf("SendSignal calls after normal exits = %d, want 0", signalCalls)
	}
}

type writerFunc func([]byte) (int, error)

func (fn writerFunc) Write(p []byte) (int, error) { return fn(p) }

func TestExecCommand_Start_EarlyReturnCancelsStreamAndStdin(t *testing.T) {
	srv := &fakeProcessServer{
		startPID:        7777,
		startStdout:     [][]byte{[]byte("chunk\n")},
		startBlockCh:    make(chan struct{}),
		startReturnedCh: make(chan struct{}),
		stdinStartedCh:  make(chan struct{}),
		stdinCanceledCh: make(chan struct{}),
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer func() {
		srv.closeCh(srv.startBlockCh)
		cleanup()
	}()

	writeErr := errors.New("stdout writer failed")
	_, err := sb.ExecCommand(t.Context(), tools.ExecCommandOptions{
		Command: []string{"cat"},
		Stdin:   strings.NewReader("payload"),
		Stdout: writerFunc(func(_ []byte) (int, error) {
			waitCh(t, srv.stdinStartedCh, "WriteStdin to start")
			return 0, writeErr
		}),
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("ExecCommand() error = %v, want %v", err, writeErr)
	}

	waitCh(t, srv.startReturnedCh, "Start stream cancellation on early return")
	waitCh(t, srv.stdinCanceledCh, "WriteStdin cancellation on early return")
}

func TestExecCommand_Start_CancelledWhileSandboxClosing(t *testing.T) {
	for range 50 {
		startedCh := make(chan struct{})
		srv := &fakeProcessServer{
			startPID:     9999,
			startedCh:    startedCh,
			startBlockCh: make(chan struct{}),
			startExit:    137,
		}
		sb, cleanup := setupTestProcessClient(t, srv, nil, "")

		ctx, cancel := context.WithCancel(t.Context())

		execDone := make(chan struct{})
		go func() {
			defer close(execDone)
			_, _ = sb.ExecCommand(ctx, tools.ExecCommandOptions{
				Command: []string{"sleep", "999"},
				Stream:  true,
			})
		}()

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for process to start")
		}

		// Cancel context and close sandbox at the same time
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cancel()
		}()
		go func() {
			defer wg.Done()
			_ = sb.Close()
		}()
		wg.Wait()

		select {
		case <-execDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ExecCommand to return")
		}
		cleanup()
	}
}

func TestExecCommand_Start_CancelledAfterSandboxClosed(t *testing.T) {
	startedCh := make(chan struct{})
	srv := &fakeProcessServer{
		startPID:     9999,
		startedCh:    startedCh,
		startBlockCh: make(chan struct{}),
		startExit:    137,
	}
	sb, cleanup := setupTestProcessClient(t, srv, nil, "")
	defer cleanup()

	ctx, cancel := context.WithCancel(t.Context())

	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		_, _ = sb.ExecCommand(ctx, tools.ExecCommandOptions{
			Command: []string{"sleep", "999"},
			Stream:  true,
		})
	}()

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for process to start")
	}

	// Close sandbox first, then cancel context
	_ = sb.Close()
	cancel()

	select {
	case <-execDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExecCommand to return")
	}

	// Verify SendSignal was NOT called because sandbox was already closed
	srv.mu.Lock()
	signalCalls := len(srv.signalCalls)
	srv.mu.Unlock()
	if signalCalls != 0 {
		t.Errorf("expected 0 SendSignal calls on closed sandbox, got %d", signalCalls)
	}
}
