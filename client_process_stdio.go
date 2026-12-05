package plugin

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/GoCodeAlone/go-plugin/runner"
)

// ProcessStdioConfig opts a Cmd-backed client into owned OS-pipe intake.
// Both sinks must be host-owned, bounded, concurrency-safe, and nonblocking.
// Original process stderr goes only to Stderr here, outside the log parser;
// ClientConfig.Stderr is unused in this mode. SyncStdout/SyncStderr are unchanged.
// These OS pipes do not cover the separate gRPC stdio or SDK producer lifecycle.
type ProcessStdioConfig struct {
	Stdout io.Writer
	Stderr io.Writer
}

type ProcessStdioStream struct {
	Read      uint64
	Delivered uint64
	EOF       bool
}

// ProcessStdioReceipt is local process/delivery accounting, not a negotiated
// capability, producer seal, authenticated provenance, or Workflow acceptance.
type ProcessStdioReceipt struct {
	HandshakeValidated bool
	Stdout             ProcessStdioStream
	Stderr             ProcessStdioStream
	NormalExit         bool
	Reaped             bool
	Drained            bool
	Complete           bool
}

var (
	ErrProcessStdioUnavailable = errors.New("validated process stdio intake is unavailable")
	errProcessStdioConfig      = errors.New("process stdio requires Cmd, explicit sinks, and exclusive pipe ownership")
	errProcessStdioRejected    = errors.New("process stdio handshake was not accepted")
)

func validateProcessStdioConfig(c *ClientConfig) error {
	if c.ProcessStdio == nil {
		return nil
	}
	if c.Cmd == nil || c.Reattach != nil || c.RunnerFunc != nil ||
		c.ProcessStdio.Stdout == nil || c.ProcessStdio.Stderr == nil ||
		c.Cmd.Process != nil || c.Cmd.Stdout != nil || c.Cmd.Stderr != nil {
		return errProcessStdioConfig
	}
	return nil
}

// WaitProcessStdio waits for normal process exit and truthful OS-pipe EOF with
// successful delivery, after Start has accepted the original handshake.
// Cancellation is sticky. The caller still owns shutdown via Client.Kill;
// cancellation alone neither kills the process nor closes a pipe.
func (c *Client) WaitProcessStdio(ctx context.Context) (ProcessStdioReceipt, error) {
	c.l.Lock()
	r := c.processStdio
	c.l.Unlock()
	if r == nil || !r.accepted() {
		return ProcessStdioReceipt{}, ErrProcessStdioUnavailable
	}
	result, err := r.intake.wait(ctx)
	return ProcessStdioReceipt{
		HandshakeValidated: true,
		Stdout:             ProcessStdioStream{Read: result.stdout.read, Delivered: result.stdout.written, EOF: result.stdout.eof},
		Stderr:             ProcessStdioStream{Read: result.stderr.read, Delivered: result.stderr.written, EOF: result.stderr.eof},
		NormalExit:         result.normalExit, Reaped: result.reaped, Drained: result.drained,
		Complete: result.complete,
	}, err
}

// processStdioRunner is selected only after the normal Cmd integrity, env,
// TLS, and socket configuration. Frozen raw intake owns Start/Wait/pipes.
// The normal Client parser is the sole handshake validator.
type processStdioRunner struct {
	cmd      *exec.Cmd
	config   ProcessStdioConfig
	intake   *rawStdioIntake
	protocol *io.PipeReader
	header   *io.PipeWriter
	decision chan struct{}
	once     sync.Once
	rejected error
}

var _ runner.Runner = (*processStdioRunner)(nil)

func newProcessStdioRunner(cmd *exec.Cmd, config ProcessStdioConfig) *processStdioRunner {
	reader, writer := io.Pipe()
	return &processStdioRunner{
		cmd: cmd, config: config, protocol: reader, header: writer,
		decision: make(chan struct{}),
	}
}

func (r *processStdioRunner) decide(err error) {
	r.once.Do(func() {
		r.rejected = err
		close(r.decision)
	})
}

func (r *processStdioRunner) accepted() bool {
	select {
	case <-r.decision:
		return r.rejected == nil
	default:
		return false
	}
}

func (r *processStdioRunner) Start(ctx context.Context) error {
	if ctx == nil {
		_ = r.protocol.CloseWithError(errRawStdioContext)
		_ = r.header.CloseWithError(errRawStdioContext)
		return errRawStdioContext
	}
	if err := ctx.Err(); err != nil {
		_ = r.protocol.CloseWithError(err)
		_ = r.header.CloseWithError(err)
		return err
	}
	intake, err := startRawStdioIntake(r.cmd, r.config.Stdout, r.config.Stderr, func(line string) error {
		// Forward only the actual bounded handshake. CR/LF normalization is
		// identical to the existing Scanner. No terminal/capability is invented.
		if _, err := io.WriteString(r.header, line+"\n"); err != nil {
			return err
		}
		// Do not deliver post-handshake stdout until every existing parser,
		// version, address, protocol and certificate check has accepted it.
		<-r.decision
		return r.rejected
	})
	if err != nil {
		_ = r.protocol.CloseWithError(err)
		_ = r.header.CloseWithError(err)
		return err
	}
	r.intake = intake
	go func() {
		<-intake.done
		// EOF here is only the synthetic handshake-reader lifetime. The
		// receipt independently requires actual EOF on both original pipes.
		_ = r.header.Close()
	}()
	return nil
}

func (r *processStdioRunner) Stdout() io.ReadCloser { return r.protocol }
func (r *processStdioRunner) Stderr() io.ReadCloser { return io.NopCloser(strings.NewReader("")) }
func (r *processStdioRunner) Name() string          { return r.cmd.Path }
func (r *processStdioRunner) ID() string {
	if r.cmd.Process == nil {
		return ""
	}
	return strconv.Itoa(r.cmd.Process.Pid)
}
func (r *processStdioRunner) Diagnose(context.Context) string {
	return "owned OS-pipe intake requires the normal go-plugin handshake"
}

func (r *processStdioRunner) Wait(ctx context.Context) error {
	// Raw intake reaps the child independently, but this runner's owner must
	// also join both delivery workers before releasing their host-owned sinks.
	// Replay only the cached process outcome; never call Cmd.Wait again.
	select {
	case <-r.intake.done:
		r.intake.mu.Lock()
		defer r.intake.mu.Unlock()
		return r.intake.result.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *processStdioRunner) Kill(context.Context) error {
	// Unblock an unaccepted header, mark forced reader closure as failure,
	// and kill only this owned direct child. The intake still reaps it.
	r.decide(errProcessStdioRejected)
	_ = r.header.CloseWithError(errProcessStdioRejected)
	_ = r.protocol.CloseWithError(errProcessStdioRejected)
	if r.intake != nil {
		r.intake.abort()
	}
	if r.cmd.Process == nil {
		return nil
	}
	err := r.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (*processStdioRunner) PluginToHost(network, address string) (string, string, error) {
	return network, address, nil
}
func (*processStdioRunner) HostToPlugin(network, address string) (string, string, error) {
	return network, address, nil
}
