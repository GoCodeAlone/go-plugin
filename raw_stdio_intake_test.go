package plugin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const rawStdioTestHandshake = "1|1|tcp|127.0.0.1:1|grpc\n"
const rawStdioTestPrefix = "benign-prefix"
const rawStdioTestStderr = "benign-stderr-without-newline\x00"

var errRawStdioTestHandshake = errors.New("inert handshake rejected")

func rawStdioTestTail() []byte {
	return append(bytes.Repeat([]byte("late-benign"), 8192), 0, 255)
}

// The subprocess emits only inert bytes. It opens no listener, loads no plugin,
// inherits no account credentials, and exits without the Go test PASS trailer.
func TestRawStdioHelperProcess(t *testing.T) {
	if os.Getenv("GO_PLUGIN_RAW_STDIO_HELPER") != "1" {
		return
	}
	write := func(file *os.File, data []byte) {
		if n, err := file.Write(data); err != nil || n != len(data) {
			os.Exit(91)
		}
	}
	mode := os.Getenv("GO_PLUGIN_RAW_STDIO_MODE")
	if mode == "hold-writer" {
		// Stdout is a duplicate of the direct child's owned output writer.
		// Stderr is a distinct readiness pipe owned by the test parent.
		write(os.Stderr, []byte("ready\n"))
		var control [1]byte
		if _, err := io.ReadFull(os.Stdin, control[:]); err != nil {
			os.Exit(92)
		}
		os.Exit(0)
	}
	header := rawStdioTestHandshake
	if mode == "bad-header" {
		header = "inert-invalid-handshake\n"
	}
	// One small write places handshake and initial raw bytes together.
	write(os.Stdout, []byte(header+rawStdioTestPrefix))
	if mode == "late" || mode == "wait" {
		var control [1]byte
		if _, err := io.ReadFull(os.Stdin, control[:]); err != nil {
			os.Exit(92)
		}
	}
	if mode != "wait" {
		write(os.Stdout, rawStdioTestTail())
		write(os.Stderr, []byte(rawStdioTestStderr))
	}
	if mode == "bad-exit" {
		os.Exit(7)
	}
	os.Exit(0)
}

type rawStdioTestBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
	seen chan struct{}
	once sync.Once
}

func newRawStdioTestBuffer() *rawStdioTestBuffer {
	return &rawStdioTestBuffer{seen: make(chan struct{})}
}

func (b *rawStdioTestBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	n, err := b.data.Write(data)
	b.mu.Unlock()
	b.once.Do(func() { close(b.seen) })
	return n, err
}

func (b *rawStdioTestBuffer) snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.data.Bytes()...)
}

func waitRawStdioTestSignal(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("owned raw-intake operation did not finish")
	}
}

func newRawStdioTestCommand(t *testing.T, mode string) (*exec.Cmd, context.Context, context.CancelFunc) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestRawStdioHelperProcess$", "-test.count=1")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"GO_PLUGIN_RAW_STDIO_HELPER=1", "GO_PLUGIN_RAW_STDIO_MODE=" + mode}
	if value := os.Getenv("SystemRoot"); value != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+value)
	}
	return cmd, ctx, cancel
}

func startRawStdioTest(t *testing.T, mode string, stdout, stderr io.Writer) (*rawStdioIntake, io.WriteCloser, rawStdioHandshake) {
	t.Helper()
	cmd, ctx, cancel := newRawStdioTestCommand(t, mode)
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	intake, err := startRawStdioIntake(cmd, stdout, stderr, func(line string) error {
		if line != strings.TrimSuffix(rawStdioTestHandshake, "\n") {
			return errRawStdioTestHandshake
		}
		return nil
	})
	if err != nil {
		_ = control.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = control.Close()
		_ = cmd.Process.Kill()
		intake.abort()
		intake.abort()
		waitRawStdioTestSignal(t, intake.done)
	})
	select {
	case header := <-intake.header:
		return intake, control, header
	case <-ctx.Done():
		t.Fatal("owned helper handshake exceeded deadline")
		return nil, nil, rawStdioHandshake{}
	}
}

func releaseRawStdioTest(t *testing.T, control io.WriteCloser) {
	t.Helper()
	if n, err := control.Write([]byte{1}); err != nil || n != 1 {
		t.Fatalf("release owned helper: %v", err)
	}
	_ = control.Close()
}

type rawStdioTestWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *rawStdioTestWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestRawStdioOwnedProcessLateBytesAndNormalExit(t *testing.T) {
	stdout, stderr := newRawStdioTestBuffer(), newRawStdioTestBuffer()
	intake, control, header := startRawStdioTest(t, "late", stdout, stderr)
	if header.err != nil {
		t.Fatal(header.err)
	}
	waitRawStdioTestSignal(t, stdout.seen)
	waitCtx := &rawStdioTestWaitContext{Context: context.Background(), entered: make(chan struct{})}
	done := make(chan struct{})
	var result rawStdioResult
	var err error
	go func() {
		result, err = intake.wait(waitCtx)
		close(done)
	}()
	waitRawStdioTestSignal(t, waitCtx.entered)
	select {
	case <-done:
		t.Fatal("receipt completed while the owned process was waiting to emit late bytes")
	default:
	}
	releaseRawStdioTest(t, control)
	waitRawStdioTestSignal(t, done)
	wantOut := append([]byte(rawStdioTestPrefix), rawStdioTestTail()...)
	if err != nil || !result.complete || !result.reaped || !result.drained || !result.normalExit || !result.stdout.eof || !result.stderr.eof ||
		!bytes.Equal(stdout.snapshot(), wantOut) || !bytes.Equal(stderr.snapshot(), []byte(rawStdioTestStderr)) ||
		result.stdout.read != uint64(len(wantOut)) || result.stdout.written != uint64(len(wantOut)) ||
		result.stderr.read != uint64(len(rawStdioTestStderr)) || result.stderr.written != uint64(len(rawStdioTestStderr)) {
		t.Fatalf("raw-byte intake/exit receipt mismatch: result=%+v error=%v", result, err)
	}
}

func TestRawStdioOwnedProcessNonzeroExitFails(t *testing.T) {
	intake, _, header := startRawStdioTest(t, "bad-exit", newRawStdioTestBuffer(), newRawStdioTestBuffer())
	if header.err != nil {
		t.Fatal(header.err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := intake.wait(ctx)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 || result.complete || result.normalExit ||
		!result.stdout.eof || !result.stderr.eof {
		t.Fatalf("abnormal exit accepted: result=%+v error=%v", result, err)
	}
}

type rawStdioTestWriter func([]byte) (int, error)

func (writer rawStdioTestWriter) Write(data []byte) (int, error) { return writer(data) }

func TestRawStdioOwnedProcessSinkFailures(t *testing.T) {
	failure := errors.New("inert sink failure")
	for _, tc := range []struct {
		name   string
		stderr bool
		short  bool
	}{
		{"stdout-error", false, false},
		{"stderr-error", true, false},
		{"stdout-short-write", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			writer := rawStdioTestWriter(func([]byte) (int, error) {
				calls.Add(1)
				if tc.short {
					return 0, nil
				}
				return 0, failure
			})
			var stdout, stderr io.Writer = newRawStdioTestBuffer(), newRawStdioTestBuffer()
			if tc.stderr {
				stderr = writer
			} else {
				stdout = writer
			}
			intake, _, header := startRawStdioTest(t, "quick", stdout, stderr)
			if header.err != nil {
				t.Fatal(header.err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := intake.wait(ctx)
			want := failure
			if tc.short {
				want = io.ErrShortWrite
			}
			if !errors.Is(err, want) || result.complete || !result.normalExit ||
				!result.stdout.eof || !result.stderr.eof || calls.Load() != 1 {
				t.Fatalf("sink failure lost/retried: result=%+v error=%v calls=%d", result, err, calls.Load())
			}
		})
	}
}

func TestRawStdioOwnedPipeClosureIsNotEOF(t *testing.T) {
	stdout := newRawStdioTestBuffer()
	intake, control, header := startRawStdioTest(t, "wait", stdout, newRawStdioTestBuffer())
	if header.err != nil {
		t.Fatal(header.err)
	}
	waitRawStdioTestSignal(t, stdout.seen)
	_ = intake.stdout.Close()
	releaseRawStdioTest(t, control)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := intake.wait(ctx)
	if !errors.Is(err, os.ErrClosed) || result.complete || result.stdout.eof || !result.normalExit {
		t.Fatalf("closed pipe became truthful EOF: result=%+v error=%v", result, err)
	}
}

func TestRawStdioCancelledWaitCannotRecover(t *testing.T) {
	stdout := newRawStdioTestBuffer()
	intake, control, header := startRawStdioTest(t, "wait", stdout, newRawStdioTestBuffer())
	if header.err != nil {
		t.Fatal(header.err)
	}
	waitRawStdioTestSignal(t, stdout.seen)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := intake.wait(ctx)
	if !errors.Is(err, context.Canceled) || result.complete {
		t.Fatalf("cancelled intake accepted: result=%+v error=%v", result, err)
	}
	releaseRawStdioTest(t, control)
	waitRawStdioTestSignal(t, intake.done)
	result, err = intake.wait(context.Background())
	if !errors.Is(err, context.Canceled) || result.complete || !result.reaped || !result.drained || !result.normalExit ||
		!result.stdout.eof || !result.stderr.eof {
		t.Fatalf("late cleanup accounting repaired cancellation: result=%+v error=%v", result, err)
	}
}

func TestRawStdioRejectedHandshakeCannotComplete(t *testing.T) {
	stdout := newRawStdioTestBuffer()
	intake, _, header := startRawStdioTest(t, "bad-header", stdout, newRawStdioTestBuffer())
	if !errors.Is(header.err, errRawStdioTestHandshake) {
		t.Fatal("invalid helper handshake was accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := intake.wait(ctx)
	if !errors.Is(err, errRawStdioTestHandshake) || result.complete || !result.normalExit || len(stdout.snapshot()) != 0 {
		t.Fatalf("rejected handshake became completion: result=%+v error=%v", result, err)
	}
}

func TestRawStdioHandshakePreservesReadAhead(t *testing.T) {
	tail := []byte("tail-without-newline\x00\xff")
	reader := bufio.NewReader(bytes.NewReader(append([]byte(rawStdioTestHandshake), tail...)))
	line, err := readRawStdioHandshake(reader)
	if err != nil || line != strings.TrimSuffix(rawStdioTestHandshake, "\n") || reader.Buffered() == 0 {
		t.Fatal("handshake/read-ahead precondition failed")
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, tail) {
		t.Fatal("handshake consumed raw read-ahead bytes")
	}
	for _, tc := range []struct {
		name string
		data string
		want error
	}{
		{"truncated", "inert-no-line-feed", io.ErrUnexpectedEOF},
		{"bounded", strings.Repeat("x", rawStdioHandshakeLimit+1) + "\n", errRawStdioHeaderLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readRawStdioHandshake(bufio.NewReader(strings.NewReader(tc.data)))
			if !errors.Is(err, tc.want) {
				t.Fatalf("framing error = %v, want %v", err, tc.want)
			}
		})
	}
}

type rawStdioWriterHolder struct {
	control io.WriteCloser
	done    chan struct{}
	err     error
}

// Both helpers are direct children of this test parent, so both can be reaped.
// No orphan, descendant discovery, process-group mutation, or external PID is used.
func startRawStdioWriterHolder(t *testing.T, writer *os.File) *rawStdioWriterHolder {
	t.Helper()
	cmd, _, cancel := newRawStdioTestCommand(t, "hold-writer")
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = readyRead.Close()
		_ = readyWrite.Close()
	})
	cmd.Stdout, cmd.Stderr = writer, readyWrite
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		_ = control.Close()
		t.Fatal(err)
	}
	_ = readyWrite.Close()
	holder := &rawStdioWriterHolder{control: control, done: make(chan struct{})}
	go func() {
		holder.err = cmd.Wait()
		close(holder.done)
	}()
	t.Cleanup(func() {
		cancel()
		_ = control.Close()
		_ = cmd.Process.Kill()
		_ = readyRead.Close()
		waitRawStdioTestSignal(t, holder.done)
	})
	ready := make(chan error, 1)
	go func() {
		var data [6]byte
		_, err := io.ReadFull(readyRead, data[:])
		if err == nil && string(data[:]) != "ready\n" {
			err = errors.New("inert holder readiness mismatch")
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owned writer holder did not become ready")
	}
	return holder
}

func TestRawStdioReapsBeforeHeldWriterDrainAndAbortFailsClosed(t *testing.T) {
	pipes, err := newRawStdioPipes()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pipes.closeAll)
	holder := startRawStdioWriterHolder(t, pipes.outWrite)
	cmd, ctx, cancel := newRawStdioTestCommand(t, "quick")
	stdout, stderr := newRawStdioTestBuffer(), newRawStdioTestBuffer()
	intake, err := startRawStdioIntakeWithPipes(cmd, stdout, stderr, func(line string) error {
		if line != strings.TrimSuffix(rawStdioTestHandshake, "\n") {
			return errRawStdioTestHandshake
		}
		return nil
	}, pipes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Process.Kill()
		intake.abort()
		waitRawStdioTestSignal(t, intake.done)
	})
	select {
	case header := <-intake.header:
		if header.err != nil {
			t.Fatal(header.err)
		}
	case <-ctx.Done():
		t.Fatal("direct helper handshake exceeded deadline")
	}
	waitRawStdioTestSignal(t, intake.reaped)
	if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
		t.Fatal("direct child was not normally reaped")
	}
	select {
	case <-holder.done:
		t.Fatal("writer holder exited before the drain test")
	default:
	}
	select {
	case <-intake.done:
		t.Fatal("intake finalized while an owned writer remained open")
	default:
	}
	intake.mu.Lock()
	before := intake.result
	intake.mu.Unlock()
	if !before.reaped || !before.normalExit || before.drained {
		t.Fatal("reaping was incorrectly coupled to drainage")
	}
	intake.abort()
	intake.abort()
	waitRawStdioTestSignal(t, intake.done)
	result, err := intake.wait(context.Background())
	if !errors.Is(err, errRawStdioAborted) || !errors.Is(err, os.ErrClosed) ||
		result.complete || !result.reaped || !result.drained || !result.normalExit || result.stdout.eof {
		t.Fatalf("forced closure became successful EOF: result=%+v error=%v", result, err)
	}
	select {
	case <-holder.done:
		t.Fatal("abort interrupted another owned helper process")
	default:
	}
	releaseRawStdioTest(t, holder.control)
	waitRawStdioTestSignal(t, holder.done)
	if holder.err != nil {
		t.Fatalf("owned holder did not exit normally: %v", holder.err)
	}
	// Later complete cleanup accounting cannot repair the sticky abort failure.
	intake.abort()
	later, err := intake.wait(context.Background())
	if !errors.Is(err, errRawStdioAborted) || later.complete || !later.reaped || !later.drained {
		t.Fatalf("cleanup repaired an aborted intake: result=%+v error=%v", later, err)
	}
}
