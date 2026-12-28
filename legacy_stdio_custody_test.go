//go:build linux || darwin

package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalplugin "github.com/GoCodeAlone/go-plugin/internal/plugin"
	grpctest "github.com/GoCodeAlone/go-plugin/test/grpc"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// This is an ordinary legacy gRPC stdio characterization, not a strict
// Workflow record acceptance test or a producer-completion receipt.
const legacyCustodyByte = byte('X')
const legacyCustodyRelease = int32(73)
const legacyCustodyWriteMarker = "one-byte-written-and-send-gated\n"

var legacyCustodyHandshake = HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "GO_PLUGIN_LEGACY_CUSTODY_COOKIE",
	MagicCookieValue: "inert-fixture",
}

type legacyCustodyGate struct {
	mode                                                 string
	entered, release                                     chan struct{}
	outcome                                              chan string
	called, wrote, intercepted, delegated, released, bad atomic.Bool
}

type legacyCustodyStream struct {
	grpc.ServerStream
	gate *legacyCustodyGate
}

// Hold only the real legacy stdio service's exact synthetic application byte.
// No other stream or message is used as evidence of this delivery boundary.
func (s *legacyCustodyStream) SendMsg(m any) error {
	g := s.gate
	d, ok := m.(*internalplugin.StdioData)
	if !ok || d.Channel != internalplugin.StdioData_STDOUT || !bytes.Equal(d.Data, []byte{legacyCustodyByte}) ||
		g.mode == "no-output" || !g.intercepted.CompareAndSwap(false, true) {
		g.bad.Store(true)
		return status.Error(codes.Internal, "unexpected fixture stdio")
	}
	close(g.entered)
	select {
	case <-s.Context().Done():
		// Do not delegate the held payload. The normal controller shutdown
		// canceled the actual stdio stream before its SendMsg reached grpc.
		g.outcome <- "cancelled-before-send"
		return s.Context().Err()
	case <-g.release:
		g.delegated.Store(true)
		if err := s.ServerStream.SendMsg(m); err != nil {
			g.outcome <- "delegated-send-error"
			return err
		}
		g.outcome <- "released-and-sent"
		return nil
	case <-time.After(8 * time.Second):
		g.bad.Store(true)
		g.outcome <- "gate-timeout"
		return status.Error(codes.DeadlineExceeded, "fixture send gate timeout")
	}
}

func (g *legacyCustodyGate) intercept(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if info.FullMethod == internalplugin.GRPCStdio_StreamStdio_FullMethodName {
		return handler(srv, &legacyCustodyStream{ServerStream: stream, gate: g})
	}
	return handler(srv, stream)
}

// The generated real unary service, rather than the convenience testInterface
// PrintStdio wrapper, can validate native Write and report setup failure.
type legacyCustodyService struct {
	grpctest.UnimplementedTestServer
	gate *legacyCustodyGate
}

func legacyCustodyMarker(name, content string) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, writeErr := io.WriteString(f, content)
	if n != len(content) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	return errors.Join(writeErr, f.Sync(), f.Close())
}

func (s *legacyCustodyService) PrintStdio(ctx context.Context, req *grpctest.PrintStdioRequest) (*emptypb.Empty, error) {
	g := s.gate
	if !g.called.CompareAndSwap(false, true) || len(req.GetStderr()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected fixture request")
	}
	if g.mode == "no-output" {
		if len(req.GetStdout()) != 0 {
			return nil, status.Error(codes.InvalidArgument, "unexpected no-output payload")
		}
		return &emptypb.Empty{}, nil
	}
	if !bytes.Equal(req.GetStdout(), []byte{legacyCustodyByte}) {
		return nil, status.Error(codes.InvalidArgument, "unexpected fixture payload")
	}
	n, err := os.Stdout.Write(req.GetStdout())
	if err != nil || n != 1 {
		return nil, status.Error(codes.Internal, "fixture write incomplete")
	}
	g.wrote.Store(true)
	select {
	case <-g.entered:
		// The real stream interceptor has accepted the exact message but
		// has not delegated SendMsg. The unary response now may overtake it.
	case <-ctx.Done():
		return nil, status.Error(codes.Canceled, "fixture RPC cancelled")
	case <-time.After(3 * time.Second):
		return nil, status.Error(codes.DeadlineExceeded, "fixture stream barrier absent")
	}
	if err := legacyCustodyMarker("write-complete", legacyCustodyWriteMarker); err != nil {
		return nil, status.Error(codes.Internal, "fixture write marker failed")
	}
	return &emptypb.Empty{}, nil
}

func (s *legacyCustodyService) Double(_ context.Context, req *grpctest.TestRequest) (*grpctest.TestResponse, error) {
	g := s.gate
	if g.mode != "released" || req.GetInput() != legacyCustodyRelease ||
		!g.intercepted.Load() || !g.wrote.Load() || !g.released.CompareAndSwap(false, true) {
		return nil, status.Error(codes.FailedPrecondition, "unexpected fixture release")
	}
	close(g.release)
	return &grpctest.TestResponse{Output: legacyCustodyRelease + 1}, nil
}

type legacyCustodyPlugin struct{ gate *legacyCustodyGate }

func (p *legacyCustodyPlugin) GRPCServer(_ *GRPCBroker, s *grpc.Server) error {
	grpctest.RegisterTestServer(s, &legacyCustodyService{gate: p.gate})
	return nil
}
func (*legacyCustodyPlugin) GRPCClient(_ context.Context, _ *GRPCBroker, c *grpc.ClientConn) (any, error) {
	return grpctest.NewTestClient(c), nil
}

// Actual owned subprocess. ServeConfig.Test is nil, so the native stdout is
// redirected through ordinary legacy stdio, rather than TestMode's mirror.
func TestLegacyStdioCustodyHelper(t *testing.T) {
	if os.Getenv("GO_PLUGIN_LEGACY_CUSTODY_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_PLUGIN_LEGACY_CUSTODY_MODE")
	if mode != "cancelled" && mode != "released" && mode != "no-output" {
		os.Exit(91)
	}
	g := &legacyCustodyGate{mode: mode, entered: make(chan struct{}), release: make(chan struct{}), outcome: make(chan string, 1)}
	Serve(&ServeConfig{
		HandshakeConfig: legacyCustodyHandshake,
		Plugins:         PluginSet{"fixture": &legacyCustodyPlugin{gate: g}},
		Logger:          hclog.NewNullLogger(),
		GRPCServer: func(opts []grpc.ServerOption) *grpc.Server {
			return grpc.NewServer(append(opts, grpc.StreamInterceptor(g.intercept))...)
		},
	})
	// grpc.Server.Stop does not promise a handler join. Before ordinary
	// process exit, explicitly await this one fixture's own cancellation/send
	// observation, within Client.Kill's two-second normal exit grace.
	outcome := "no-output"
	if mode != "no-output" {
		select {
		case outcome = <-g.outcome:
		case <-time.After(500 * time.Millisecond):
			os.Exit(92)
		}
	}
	good := g.called.Load() && !g.bad.Load()
	switch mode {
	case "cancelled":
		good = good && g.wrote.Load() && g.intercepted.Load() && !g.delegated.Load() && !g.released.Load() && outcome == "cancelled-before-send"
	case "released":
		good = good && g.wrote.Load() && g.intercepted.Load() && g.delegated.Load() && g.released.Load() && outcome == "released-and-sent"
	case "no-output":
		good = good && !g.wrote.Load() && !g.intercepted.Load() && !g.delegated.Load() && !g.released.Load()
	}
	if !good {
		os.Exit(93)
	}
	if err := legacyCustodyMarker("terminal", outcome+"\n"); err != nil {
		os.Exit(94)
	}
	os.Exit(0)
}

// Nonblocking synchronous capture, bounded and safe even if a legacy receive
// worker outlives Client.Kill. We do not claim Kill joins that worker.
type legacyCustodySink struct {
	mu       sync.Mutex
	data     []byte
	overflow bool
	observed chan struct{}
	once     sync.Once
}

func (s *legacyCustodySink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) > 64-len(s.data) {
		s.overflow = true
		return 0, errors.New("fixture capture overflow")
	}
	s.data = append(s.data, p...)
	if len(p) > 0 {
		s.once.Do(func() { close(s.observed) })
	}
	return len(p), nil
}
func (s *legacyCustodySink) snapshot() ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.data), s.overflow
}
func legacyCustodyReadMarker(t *testing.T, path, want string) {
	t.Helper()
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0600 || before.Size() != int64(len(want)) {
		t.Fatalf("fixture marker missing or invalid shape: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, statErr := f.Stat()
	b, readErr := io.ReadAll(io.LimitReader(f, 128))
	closeErr := f.Close()
	if statErr != nil || readErr != nil || closeErr != nil || !os.SameFile(before, info) || string(b) != want {
		t.Fatalf("fixture marker mismatch: %v", errors.Join(statErr, readErr, closeErr))
	}
}

func TestLegacyStdioCustody(t *testing.T) {
	for _, mode := range []string{"cancelled", "released", "no-output"} {
		t.Run(mode, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "gp-legacy-")
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(exe)
			if err != nil {
				t.Fatal(err)
			}
			h := sha256.New()
			_, copyErr := io.Copy(h, f)
			if err := errors.Join(copyErr, f.Close()); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestLegacyStdioCustodyHelper$", "-test.count=1")
			cmd.Dir = root
			cmd.Env = []string{"GO_PLUGIN_LEGACY_CUSTODY_HELPER=1", "GO_PLUGIN_LEGACY_CUSTODY_MODE=" + mode, "TMPDIR=" + root}
			sink := &legacyCustodySink{observed: make(chan struct{})}
			stderr := &legacyCustodySink{observed: make(chan struct{})}
			client := NewClient(&ClientConfig{
				HandshakeConfig: legacyCustodyHandshake,
				Plugins:         PluginSet{"fixture": &legacyCustodyPlugin{}},
				Cmd:             cmd, SkipHostEnv: true, StartTimeout: 5 * time.Second, AutoMTLS: true,
				SecureConfig: &SecureConfig{Checksum: h.Sum(nil), Hash: sha256.New()},
				Logger:       hclog.NewNullLogger(), AllowedProtocols: []Protocol{ProtocolGRPC},
				SyncStdout: sink, SyncStderr: stderr,
				UnixSocketConfig: &UnixSocketConfig{TempDir: root},
			})
			done := make(chan struct{})
			var stopOnce, forceOnce sync.Once
			forced := false
			stop := func() error {
				stopOnce.Do(func() { go func() { client.Kill(); close(done) }() })
				select {
				case <-done:
					if forced {
						return errors.New("fixture forced cleanup")
					}
					return nil
				case <-time.After(5 * time.Second):
					forced = true
					// Owned subprocess only, on a setup/cleanup deadline.
					// Client.Kill remains the sole reaper; never call Wait.
					forceOnce.Do(func() {
						if cmd.Process != nil {
							_ = cmd.Process.Kill()
						}
					})
					select {
					case <-done:
						return errors.New("fixture shutdown deadline")
					case <-time.After(2 * time.Second):
						return errors.New("fixture shutdown unresolved")
					}
				}
			}
			t.Cleanup(func() {
				if err := stop(); err != nil {
					t.Error(err)
					return
				}
				if cmd.Process != nil && cmd.ProcessState == nil {
					t.Error("fixture process not reaped")
					return
				}
				if !t.Failed() {
					if err := os.RemoveAll(root); err != nil {
						t.Error(err)
					}
				}
			})
			protocol, err := client.Client()
			if err != nil {
				t.Fatalf("fixture client setup: %v", err)
			}
			raw, err := protocol.Dispense("fixture")
			if err != nil {
				t.Fatal(err)
			}
			rpc, ok := raw.(grpctest.TestClient)
			if !ok {
				t.Fatal("fixture generated RPC missing")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			request := &grpctest.PrintStdioRequest{}
			if mode != "no-output" {
				request.Stdout = []byte{legacyCustodyByte}
			}
			if response, err := rpc.PrintStdio(ctx, request); err != nil || response == nil {
				t.Fatalf("fixture unary did not complete: %v", err)
			}
			if mode != "no-output" {
				legacyCustodyReadMarker(t, filepath.Join(root, "write-complete"), legacyCustodyWriteMarker)
			}
			if data, overflow := sink.snapshot(); len(data) != 0 || overflow {
				t.Fatal("fixture gate did not hold stdout independently of unary response")
			}
			wantOutcome := "no-output\n"
			var want []byte
			if mode == "released" {
				response, err := rpc.Double(ctx, &grpctest.TestRequest{Input: legacyCustodyRelease})
				if err != nil || response == nil || response.GetOutput() != legacyCustodyRelease+1 {
					t.Fatalf("fixture release failed: %v", err)
				}
				select {
				case <-sink.observed:
				case <-ctx.Done():
					t.Fatal("fixture positive control did not deliver")
				}
				want = []byte{legacyCustodyByte}
				wantOutcome = "released-and-sent\n"
			} else if mode == "cancelled" {
				wantOutcome = "cancelled-before-send\n"
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
				t.Fatal("fixture did not exit normally and reap")
			}
			legacyCustodyReadMarker(t, filepath.Join(root, "terminal"), wantOutcome)
			if mode == "no-output" {
				if _, err := os.Lstat(filepath.Join(root, "write-complete")); !os.IsNotExist(err) {
					t.Fatal("fixture no-output produced write evidence")
				}
			}
			got, overflow := sink.snapshot()
			if overflow || !bytes.Equal(got, want) {
				t.Fatal("fixture observed unexpected legacy stdout")
			}
			if data, overflow := stderr.snapshot(); len(data) != 0 || overflow {
				t.Fatal("fixture observed unexpected mirrored stderr")
			}
			// The cancelled case deliberately characterizes a lost byte after
			// a successful real unary RPC, rather than claiming strict RED.
			// No capture-drain or legacy delivery-completion receipt exists.
		})
	}
}
