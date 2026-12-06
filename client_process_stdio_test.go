package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
)

const processStdioLateLine = "benign stderr after Serve returned\n"

var processStdioHandshake = HandshakeConfig{
	ProtocolVersion: 1, MagicCookieKey: "GO_PLUGIN_PROCESS_STDIO_COOKIE",
	MagicCookieValue: "inert-process-fixture",
}

// A real go-plugin server. The only application output uses the captured
// original stderr AFTER Serve returns. There is no extra protocol frame,
// sleep, credential, descendant process, or assignment to global stdout/stderr.
func TestProcessStdioPluginHelper(t *testing.T) {
	if os.Getenv("GO_PLUGIN_PROCESS_STDIO_HELPER") != "1" {
		return
	}
	originalStderr := os.Stderr
	handshake := processStdioHandshake
	if os.Getenv("GO_PLUGIN_PROCESS_STDIO_MODE") == "version" {
		handshake.ProtocolVersion = 2
	}
	Serve(&ServeConfig{
		HandshakeConfig: handshake, Plugins: PluginSet{},
		GRPCServer: DefaultGRPCServer, Logger: hclog.NewNullLogger(),
	})
	n, err := io.WriteString(originalStderr, processStdioLateLine)
	if err != nil || n != len(processStdioLateLine) {
		os.Exit(91)
	}
	if os.Getenv("GO_PLUGIN_PROCESS_STDIO_MODE") == "nonzero" {
		os.Exit(17)
	}
	os.Exit(0)
}

func processStdioFixture(t *testing.T, mode string) (*ClientConfig, *exec.Cmd) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("this fixture admits only owned Unix-domain plugin sockets")
	}
	// A short owned path also stays within Darwin's Unix socket path bound.
	root, err := os.MkdirTemp("/tmp", "gp-stdio-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestProcessStdioPluginHelper$")
	cmd.Dir = root
	cmd.Env = []string{
		"GO_PLUGIN_PROCESS_STDIO_HELPER=1",
		"GO_PLUGIN_PROCESS_STDIO_MODE=" + mode,
		"TMPDIR=" + root,
	}
	file, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("read owned executable: %v / %v", copyErr, closeErr)
	}
	return &ClientConfig{
		HandshakeConfig: processStdioHandshake, Plugins: PluginSet{}, Cmd: cmd,
		SkipHostEnv: true, StartTimeout: 8 * time.Second, AutoMTLS: true,
		SecureConfig: &SecureConfig{Checksum: hash.Sum(nil), Hash: sha256.New()},
		Logger:       hclog.NewNullLogger(),
	}, cmd
}

type processStdioRefusingSink struct{}

var errProcessStdioTestSink = errors.New("inert owned sink refusal")

func (processStdioRefusingSink) Write([]byte) (int, error) {
	return 0, errProcessStdioTestSink
}

func TestProcessStdioRealPlugin(t *testing.T) {
	for _, mode := range []string{"normal", "sink", "cancel", "nonzero", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			config, cmd := processStdioFixture(t, mode)
			var stdout, stderr bytes.Buffer
			if mode == "legacy" {
				config.Stderr = &stderr
			} else {
				sink := io.Writer(&stderr)
				if mode == "sink" {
					sink = processStdioRefusingSink{}
				}
				config.ProcessStdio = &ProcessStdioConfig{Stdout: &stdout, Stderr: sink}
			}
			client := NewClient(config)
			t.Cleanup(client.Kill)
			protocol, err := client.Client()
			if err != nil {
				t.Fatal(err)
			}
			if err := protocol.Ping(); err != nil {
				t.Fatal(err)
			}
			if mode == "cancel" {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				receipt, err := client.WaitProcessStdio(ctx)
				if !errors.Is(err, context.Canceled) || receipt.Complete {
					t.Fatalf("cancelled pending wait: %+v / %v", receipt, err)
				}
			}
			// Kill follows the existing graceful Close path. The helper writes
			// its late line only after the real server has returned from Serve.
			client.Kill()
			if cmd.ProcessState == nil {
				t.Fatal("owned direct child was not reaped")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			receipt, err := client.WaitProcessStdio(ctx)
			if mode == "legacy" {
				if !errors.Is(err, ErrProcessStdioUnavailable) || client.processStdio != nil ||
					stderr.String() != processStdioLateLine {
					t.Fatalf("legacy route changed: %+v / %v / %q", receipt, err, stderr.String())
				}
				return
			}
			if !receipt.HandshakeValidated || !receipt.Reaped || !receipt.Drained ||
				!receipt.Stdout.EOF || !receipt.Stderr.EOF || stdout.Len() != 0 {
				t.Fatalf("incomplete accounting or handshake leaked: %+v / %v", receipt, err)
			}
			if mode == "nonzero" {
				if err == nil || receipt.Complete || receipt.NormalExit {
					t.Fatalf("nonzero exit accepted: %+v / %v", receipt, err)
				}
			} else if !receipt.NormalExit {
				t.Fatalf("expected normal exit: %+v / %v", receipt, err)
			}
			switch mode {
			case "sink":
				if !errors.Is(err, errProcessStdioTestSink) || receipt.Complete ||
					receipt.Stderr.Read != uint64(len(processStdioLateLine)) || receipt.Stderr.Delivered != 0 {
					t.Fatalf("sink failure accepted: %+v / %v", receipt, err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || receipt.Complete {
					t.Fatalf("late completion repaired cancellation: %+v / %v", receipt, err)
				}
			case "normal":
				if err != nil || !receipt.Complete {
					t.Fatalf("normal delivery refused: %+v / %v", receipt, err)
				}
			}
			if mode != "sink" && (stderr.String() != processStdioLateLine ||
				receipt.Stderr.Read != uint64(len(processStdioLateLine)) ||
				receipt.Stderr.Delivered != uint64(len(processStdioLateLine))) {
				t.Fatalf("late original stderr lost: %+v / %q", receipt, stderr.String())
			}
		})
	}
}

func TestProcessStdioPreservesAdmission(t *testing.T) {
	for _, mode := range []string{"checksum", "version", "occupied-pipe"} {
		t.Run(mode, func(t *testing.T) {
			config, cmd := processStdioFixture(t, mode)
			var stdout, stderr bytes.Buffer
			config.ProcessStdio = &ProcessStdioConfig{Stdout: &stdout, Stderr: &stderr}
			switch mode {
			case "checksum":
				config.SecureConfig.Checksum[0] ^= 0xff
			case "occupied-pipe":
				cmd.Stdout = io.Discard
			}
			client := NewClient(config)
			t.Cleanup(client.Kill)
			_, err := client.Start()
			if err == nil {
				t.Fatal("invalid launch or handshake was accepted")
			}
			if mode == "version" && !strings.HasPrefix(err.Error(), "Incompatible API version with plugin.") {
				t.Fatalf("version fixture did not reach protocol negotiation: %v", err)
			}
			client.Kill()
			if stdout.Len() != 0 {
				t.Fatal("rejected handshake delivered application stdout")
			}
			if mode != "version" {
				if cmd.Process != nil || client.processStdio != nil {
					t.Fatal("prelaunch rejection still started a runner")
				}
			} else if cmd.ProcessState == nil {
				t.Fatal("rejected version left an unjoined process")
			}
			if mode == "checksum" && !errors.Is(err, ErrChecksumsDoNotMatch) {
				t.Fatalf("existing checksum check was bypassed: %v", err)
			}
			if receipt, err := client.WaitProcessStdio(context.Background()); !errors.Is(err, ErrProcessStdioUnavailable) || receipt.Complete {
				t.Fatalf("rejected startup advertised completion: %+v / %v", receipt, err)
			}
		})
	}
}
