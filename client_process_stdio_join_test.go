package plugin

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const processStdioPendingDiagnostic = "benign pending host diagnostic\n"

// This owned helper opens no socket. Its inherited control pipe orders the
// incompatible handshake after the parent has observed the diagnostic worker.
func TestProcessStdioForcedJoinHelper(t *testing.T) {
	if os.Getenv("GO_PLUGIN_PROCESS_STDIO_MODE") != "forced-join" {
		return
	}
	control := os.NewFile(3, "owned-handshake-control")
	if control == nil {
		os.Exit(91)
	}
	defer control.Close()
	if n, err := io.WriteString(os.Stderr, processStdioPendingDiagnostic); err != nil || n != len(processStdioPendingDiagnostic) {
		os.Exit(92)
	}
	var ready [1]byte
	if _, err := io.ReadFull(control, ready[:]); err != nil {
		os.Exit(93)
	}
	if _, err := io.WriteString(os.Stdout, "1|2|tcp|127.0.0.1:1|grpc\nrejected application bytes"); err != nil {
		os.Exit(94)
	}
	// Cleanup guard only: the real failed-start path must kill this process.
	<-time.NewTimer(15 * time.Second).C
	os.Exit(95)
}

// The finite gate is test-only scheduling instrumentation: it models a worker
// paused in a host callback. It is NOT a supported production blocking sink or
// a bounded-Kill guarantee. ProcessStdioConfig's nonblocking contract is intact.
// Storage and gate duration are bounded, and every failure cleanup releases it.
type processStdioJoinSink struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	data    []byte
	expired bool
	retired bool
	late    bool
}

func (s *processStdioJoinSink) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	guard := time.NewTimer(10 * time.Second)
	defer guard.Stop()
	select {
	case <-s.release:
	case <-guard.C:
		s.mu.Lock()
		s.expired = true
		s.mu.Unlock()
		return 0, errors.New("owned test sink gate expired")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		s.late = true
		return 0, errors.New("write after sink retirement")
	}
	if len(p) > 64-len(s.data) {
		return 0, errors.New("owned test sink bound exceeded")
	}
	s.data = append(s.data, p...)
	return len(p), nil
}

func TestProcessStdioFailedStartKillJoinsIntakeSocketless(t *testing.T) {
	config, cmd := processStdioFixture(t, "forced-join")
	cmd.Args = []string{cmd.Path, "-test.run=^TestProcessStdioForcedJoinHelper$", "-test.count=1"}
	config.StartTimeout = 3 * time.Second
	controlRead, controlWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.ExtraFiles = []*os.File{controlRead}
	sink := &processStdioJoinSink{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(sink.release) }) }
	stdout := newRawStdioTestBuffer()
	config.ProcessStdio = &ProcessStdioConfig{Stdout: stdout, Stderr: sink}
	client := NewClient(config)
	started := make(chan struct{})
	var startErr error
	t.Cleanup(func() {
		release()
		_ = controlRead.Close()
		_ = controlWrite.Close()
		waitRawStdioTestSignal(t, started)
		client.Kill()
	})
	go func() {
		_, startErr = client.Start()
		close(started)
	}()
	waitRawStdioTestSignal(t, sink.entered)
	releaseRawStdioTest(t, controlWrite)
	waitRawStdioTestSignal(t, started)
	_ = controlRead.Close()
	if startErr == nil || !strings.HasPrefix(startErr.Error(), "Incompatible API version with plugin.") {
		t.Fatalf("fixture did not reach real version rejection: %v", startErr)
	}
	r := client.processStdio
	if r == nil || r.intake == nil || r.accepted() {
		t.Fatal("expected rejected owned intake")
	}
	waitRawStdioTestSignal(t, r.intake.reaped)
	if cmd.ProcessState == nil || cmd.ProcessState.Success() {
		t.Fatal("forced failed-start child was not reaped with failure")
	}
	select {
	case <-r.intake.done:
		t.Fatal("intake finished while its diagnostic worker was held")
	default:
	}
	killed := make(chan struct{})
	go func() {
		client.Kill()
		close(killed)
	}()
	t.Cleanup(func() { release(); waitRawStdioTestSignal(t, killed) })

	// The explicit gate and observed reap establish the state. A real deadline
	// checks Wait's cancellation boundary; no sleep supplies ordering. The old
	// reaped-only Wait returns the process error here instead of the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := r.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runner Wait returned before intake completion: %v", err)
	}
	select {
	case <-killed:
		t.Fatal("Client.Kill returned with an outstanding raw worker")
	default:
	}
	release()
	waitRawStdioTestSignal(t, killed)
	select {
	case <-r.intake.done:
	default:
		t.Fatal("Client.Kill did not join full intake completion")
	}
	result, intakeErr := r.intake.wait(context.Background())
	if !result.reaped || !result.drained || result.normalExit || result.complete || !errors.Is(intakeErr, errRawStdioAborted) {
		t.Fatalf("forced cleanup became successful delivery: %+v / %v", result, intakeErr)
	}
	for i := 0; i < 2; i++ {
		if err := r.Wait(context.Background()); err != result.waitErr || err == nil {
			t.Fatalf("completed Wait did not replay the cached process error: %v", err)
		}
	}
	if receipt, err := client.WaitProcessStdio(context.Background()); !errors.Is(err, ErrProcessStdioUnavailable) || receipt.Complete {
		t.Fatalf("rejected startup advertised a receipt: %+v / %v", receipt, err)
	}
	sink.mu.Lock()
	sink.retired = true
	data, expired, late := string(sink.data), sink.expired, sink.late
	sink.mu.Unlock()
	if data != processStdioPendingDiagnostic || expired || late || len(stdout.snapshot()) != 0 {
		t.Fatalf("sink custody or rejected stdout changed: diagnostic=%q expired=%t late=%t", data, expired, late)
	}
}
