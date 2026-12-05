package plugin

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const rawStdioHandshakeLimit = 64 * 1024

var (
	errRawStdioConfig     = errors.New("raw stdio intake requires an owned unstarted command and explicit sinks")
	errRawStdioHeaderLong = errors.New("raw stdio handshake exceeds its bound")
	errRawStdioCount      = errors.New("raw stdio returned an invalid byte count")
	errRawStdioContext    = errors.New("raw stdio wait requires a context")
	errRawStdioIncomplete = errors.New("raw stdio intake is incomplete")
	errRawStdioAborted    = errors.New("raw stdio owner aborted intake")
)

type rawStdioStreamResult struct {
	read     uint64
	written  uint64
	eof      bool
	readErr  error
	writeErr error
}

type rawStdioResult struct {
	stdout       rawStdioStreamResult
	stderr       rawStdioStreamResult
	normalExit   bool
	reaped       bool
	drained      bool
	complete     bool
	handshakeErr error
	waitErr      error
}

type rawStdioHandshake struct {
	line string
	err  error
}

// rawStdioIntake is an explicit opt-in, private transport component.
// Client.Start selects it only for explicit ProcessStdio configuration.
// The default runner, GRPCStdio, and Close implementations are unchanged.
// It owns only the pipes it creates, never process-global stdout/stderr.
// Its receipt covers these OS pipes and normal exit, not SDK producer sealing,
// negotiated capability, peer identity, or Workflow record acceptance.
type rawStdioIntake struct {
	mu          sync.Mutex
	result      rawStdioResult
	waitFailure error
	finished    bool
	abortOnce   sync.Once
	abortErr    error
	reaped      chan struct{}
	header      chan rawStdioHandshake
	done        chan struct{}
	stdout      *os.File
	stderr      *os.File
}

// validate must perform the caller's existing handshake validation. Reading one
// bounded line here does not itself validate the plugin protocol or capability.
// The caller owns command cancellation and must use bounded host-owned sinks.
func startRawStdioIntake(cmd *exec.Cmd, stdoutSink, stderrSink io.Writer, validate func(string) error) (*rawStdioIntake, error) {
	if !validRawStdioCommand(cmd, stdoutSink, stderrSink, validate) {
		return nil, errRawStdioConfig
	}
	pipes, err := newRawStdioPipes()
	if err != nil {
		return nil, err
	}
	return startRawStdioIntakeWithPipes(cmd, stdoutSink, stderrSink, validate, pipes)
}

type rawStdioPipes struct {
	outRead  *os.File
	outWrite *os.File
	errRead  *os.File
	errWrite *os.File
}

func newRawStdioPipes() (rawStdioPipes, error) {
	var p rawStdioPipes
	var err error
	p.outRead, p.outWrite, err = os.Pipe()
	if err == nil {
		p.errRead, p.errWrite, err = os.Pipe()
	}
	if err != nil {
		p.closeAll()
	}
	return p, err
}

func (p rawStdioPipes) closeAll() {
	for _, file := range []*os.File{p.outRead, p.outWrite, p.errRead, p.errWrite} {
		if file != nil {
			_ = file.Close()
		}
	}
}

func validRawStdioCommand(cmd *exec.Cmd, stdoutSink, stderrSink io.Writer, validate func(string) error) bool {
	return cmd != nil && cmd.Process == nil && cmd.Stdout == nil && cmd.Stderr == nil &&
		stdoutSink != nil && stderrSink != nil && validate != nil
}

// This private entry point transfers ownership of newly allocated pipe handles.
// It permits the regression fixture to give another owned child a duplicate
// writer before launch. Callers must never pass global or borrowed handles.
func startRawStdioIntakeWithPipes(cmd *exec.Cmd, stdoutSink, stderrSink io.Writer, validate func(string) error, pipes rawStdioPipes) (*rawStdioIntake, error) {
	if !validRawStdioCommand(cmd, stdoutSink, stderrSink, validate) ||
		pipes.outRead == nil || pipes.outWrite == nil || pipes.errRead == nil || pipes.errWrite == nil {
		pipes.closeAll()
		return nil, errRawStdioConfig
	}
	outRead, errRead := pipes.outRead, pipes.errRead
	cmd.Stdout, cmd.Stderr = pipes.outWrite, pipes.errWrite
	err := cmd.Start()
	_ = pipes.outWrite.Close()
	_ = pipes.errWrite.Close()
	if err != nil {
		pipes.closeAll()
		return nil, err
	}
	s := &rawStdioIntake{
		header: make(chan rawStdioHandshake, 1),
		done:   make(chan struct{}),
		reaped: make(chan struct{}),
		stdout: outRead,
		stderr: errRead,
	}
	outDone, errDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(outDone)
		defer outRead.Close()
		reader := bufio.NewReader(outRead)
		line, headerErr := readRawStdioHandshake(reader)
		if headerErr == nil {
			headerErr = validate(line)
		}
		s.header <- rawStdioHandshake{line: line, err: headerErr}
		close(s.header)
		// On rejected startup, drain without delivery and retain the failure.
		// This prevents a rejected child blocking forever on its output pipe.
		dst := stdoutSink
		if headerErr != nil {
			dst = nil
		}
		result := copyRawStdio(reader, dst)
		s.mu.Lock()
		s.result.stdout, s.result.handshakeErr = result, headerErr
		s.mu.Unlock()
	}()
	go func() {
		defer close(errDone)
		defer errRead.Close()
		// Pre-validation stderr is untrusted, out-of-band diagnostics only.
		// Delivery here never authenticates it or makes it workflow output.
		result := copyRawStdio(errRead, stderrSink)
		s.mu.Lock()
		s.result.stderr = result
		s.mu.Unlock()
	}()
	go func() {
		// Reap the direct child exactly once, independently of pipe drainage.
		// Cmd.Wait does not own these externally supplied pipe readers.
		waitErr := cmd.Wait()
		normal := waitErr == nil && cmd.ProcessState != nil && cmd.ProcessState.Success()
		if !normal && waitErr == nil {
			waitErr = errRawStdioIncomplete
		}
		s.mu.Lock()
		s.result.waitErr, s.result.normalExit = waitErr, normal
		s.result.reaped = true
		s.mu.Unlock()
		close(s.reaped)
	}()
	go func() {
		<-outDone
		<-errDone
		<-s.reaped
		s.mu.Lock()
		s.result.drained = true
		s.finished = true
		s.mu.Unlock()
		close(s.done)
	}()
	return s, nil
}

// abort is an idempotent, host-owner-only operation: no wire method exposes it.
// Mark failure before closing only our owned readers, so forced closure cannot
// be classified as clean EOF. It does not kill a process or claim cleanup.
// The owner must still await done and separately join every process it owns.
func (s *rawStdioIntake) abort() {
	s.abortOnce.Do(func() {
		s.mu.Lock()
		if s.finished {
			s.mu.Unlock()
			return
		}
		s.abortErr = errRawStdioAborted
		s.mu.Unlock()
		_ = s.stdout.Close()
		_ = s.stderr.Close()
	})
}

func readRawStdioHandshake(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > rawStdioHandshakeLimit-len(line) {
			return "", errRawStdioHeaderLong
		}
		line = append(line, part...)
		switch err {
		case nil:
			value := strings.TrimSuffix(string(line), "\n")
			return strings.TrimSuffix(value, "\r"), nil
		case bufio.ErrBufferFull:
		case io.EOF:
			return "", io.ErrUnexpectedEOF
		default:
			return "", err
		}
	}
}

// After a sink failure, continue draining but never write to that sink again.
// The receipt retains the failure and undelivered-byte count; no pass is issued.
// A nil sink is used only to drain an already-rejected handshake.
func copyRawStdio(reader io.Reader, writer io.Writer) rawStdioStreamResult {
	var result rawStdioStreamResult
	buffer := make([]byte, 32*1024)
	emptyReads := 0
	for {
		n, readErr := reader.Read(buffer)
		if n < 0 || n > len(buffer) || uint64(n) > ^uint64(0)-result.read {
			result.readErr = errRawStdioCount
			return result
		}
		if n > 0 {
			emptyReads = 0
			result.read += uint64(n)
			if writer != nil && result.writeErr == nil {
				written, err := writer.Write(buffer[:n])
				if written < 0 || written > n || uint64(written) > ^uint64(0)-result.written {
					result.writeErr = errRawStdioCount
				} else {
					result.written += uint64(written)
					if err != nil {
						result.writeErr = err
					} else if written != n {
						result.writeErr = io.ErrShortWrite
					}
				}
			}
		} else if readErr == nil {
			emptyReads++
			if emptyReads >= 100 {
				result.readErr = io.ErrNoProgress
				return result
			}
		}
		if readErr == io.EOF {
			result.eof = true
			return result
		}
		if readErr != nil {
			result.readErr = readErr
			return result
		}
	}
}

// wait never stops a process or manufactures EOF. A cancellation returned while
// intake is pending remains a failure even if the process later exits normally.
// It is not a cleanup receipt: after a failed wait the owner may abort, then
// await done to obtain final reaped/drained accounting. A result already
// committed by the workers is replayed unchanged.
func (s *rawStdioIntake) wait(ctx context.Context) (rawStdioResult, error) {
	if ctx == nil {
		return rawStdioResult{}, errRawStdioContext
	}
	s.mu.Lock()
	finished := s.finished
	s.mu.Unlock()
	if !finished {
		select {
		case <-s.done:
		case <-ctx.Done():
			s.mu.Lock()
			if !s.finished && s.waitFailure == nil {
				s.waitFailure = ctx.Err()
				if s.waitFailure == nil {
					s.waitFailure = errRawStdioContext
				}
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.result
	err := errors.Join(s.waitFailure, s.abortErr, result.handshakeErr,
		result.stdout.readErr, result.stdout.writeErr,
		result.stderr.readErr, result.stderr.writeErr, result.waitErr)
	result.complete = s.finished && result.reaped && result.drained && result.normalExit &&
		result.stdout.eof && result.stderr.eof && err == nil
	if !result.complete && err == nil {
		err = errRawStdioIncomplete
	}
	return result, err
}
