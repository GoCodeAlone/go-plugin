// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package plugin

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"

	internalplugin "github.com/GoCodeAlone/go-plugin/internal/plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const DirectProcessStdioCapability = "go-plugin/direct-process-stdio/v1"
const envDirectProcessStdio = "PLUGIN_DIRECT_PROCESS_STDIO"

var ErrDirectProcessStdio = errors.New("matched direct process stdio is required")

// DirectProcessStdioRequested is a launch request, not authentication or a seal.
// The provider must explicitly opt into ServeConfig.DirectProcessStdio as well.
func DirectProcessStdioRequested() bool {
	return os.Getenv(envDirectProcessStdio) == DirectProcessStdioCapability
}

func directProcessStdioEnvironment(source []string, required bool) []string {
	return directProcessStdioEnvironmentForOS(source, required, runtime.GOOS)
}

func directProcessStdioEnvironmentForOS(source []string, required bool, goos string) []string {
	result := make([]string, 0, len(source)+1)
	for _, item := range source {
		name, _, _ := strings.Cut(item, "=")
		reserved := name == envDirectProcessStdio
		if goos == "windows" {
			reserved = strings.EqualFold(name, envDirectProcessStdio)
		}
		if !reserved {
			result = append(result, item)
		}
	}
	if required {
		result = append(result, envDirectProcessStdio+"="+DirectProcessStdioCapability)
	}
	return result
}

func validateDirectProcessStdioHandshake(protocol Protocol, parts []string) error {
	if protocol != ProtocolGRPC || len(parts) != 8 || parts[7] != DirectProcessStdioCapability {
		return ErrDirectProcessStdio
	}
	return nil
}

// ProcessStdioShutdownReceipt retains the shutdown RPC outcome separately.
// The existing controller stops its own gRPC server inside Shutdown, so an
// Unavailable result is not an acknowledgement. Only the normal-exit/intake
// receipt can establish successful process completion and delivery.
type ProcessStdioShutdownReceipt struct {
	ProcessStdioReceipt
	ShutdownRPCError error
}

// ShutdownProcessStdio must follow a successful producer seal. It operates on
// this client's existing connection and owned process only. Shutdown has one
// owner; the higher-level record session makes completion sticky and idempotent.
func (c *Client) ShutdownProcessStdio(ctx context.Context) (ProcessStdioShutdownReceipt, error) {
	var result ProcessStdioShutdownReceipt
	if ctx == nil {
		return result, errors.New("process stdio shutdown context is required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return result, errors.New("process stdio shutdown deadline is required")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	c.l.Lock()
	rpc, ok := c.client.(*GRPCClient)
	required := c.config.RequireDirectProcessStdio && c.processStdio != nil
	c.l.Unlock()
	if !required || !ok {
		return result, ErrDirectProcessStdio
	}

	// After connection closure, Kill cannot hang in its legacy controller
	// call. Forced cleanup uses the frozen owned intake's abort/join path;
	// forced reader closure cannot satisfy the receipt below.
	cleanupNeeded := true
	defer func() {
		if cleanupNeeded {
			c.Kill()
		}
	}()
	_, result.ShutdownRPCError = rpc.controller.Shutdown(ctx, &internalplugin.Empty{})
	brokerErr := rpc.broker.Close()
	connectionErr := rpc.Conn.Close()
	receipt, deliveryErr := c.WaitProcessStdio(ctx)
	result.ProcessStdioReceipt = receipt
	if err := errors.Join(ctx.Err(), deliveryErr, brokerErr, connectionErr); err != nil {
		return result, err
	}
	if !receipt.HandshakeValidated || !receipt.NormalExit || !receipt.Reaped ||
		!receipt.Drained || !receipt.Complete ||
		!receipt.Stdout.EOF || !receipt.Stderr.EOF ||
		receipt.Stdout.Read != receipt.Stdout.Delivered ||
		receipt.Stderr.Read != receipt.Stderr.Delivered {
		return result, errors.New("process stdio completion receipt is incomplete")
	}
	if result.ShutdownRPCError != nil && status.Code(result.ShutdownRPCError) != codes.Unavailable {
		return result, result.ShutdownRPCError
	}
	joined := make(chan struct{})
	go func() {
		c.clientWaitGroup.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-ctx.Done():
		return result, ctx.Err()
	}
	// Normal completion must not invoke a second abort/kill after its receipt.
	// These are the same owned socket/runner retirement steps used by Kill.
	c.l.Lock()
	socketDir := c.unixSocketCfg.socketDir
	c.runner = nil
	c.l.Unlock()
	cleanupNeeded = false
	if socketDir != "" {
		if err := os.RemoveAll(socketDir); err != nil {
			return result, err
		}
	}
	return result, ctx.Err()
}
