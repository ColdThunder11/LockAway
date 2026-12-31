package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coldthunder11/lockaway/pkg/sdk"
)

// NewRemoteTransport creates a Streamable HTTP client transport targeting a running LockAway
// service's /mcp endpoint over either HTTP (http://127.0.0.1:8080) or a Windows Named Pipe
// (\\.\pipe\lockaway), optionally authenticating with bearerToken.
func NewRemoteTransport(baseURL, bearerToken string) *mcp.StreamableClientTransport {
	httpBase, hc := sdk.NewEndpointHTTPClient(baseURL, bearerToken)
	endpoint := strings.TrimRight(httpBase, "/")
	if !strings.HasSuffix(endpoint, "/mcp") {
		endpoint += "/mcp"
	}
	return &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           hc,
		DisableStandaloneSSE: true,
	}
}

// RunStdioProxy bridges MCP JSON-RPC messages over stdin/stdout to a running LockAway
// background service's Streamable HTTP /mcp endpoint, allowing non-admin local MCP clients
// (e.g. Claude Desktop, Cursor, VS Code) to execute container tools without elevation.
func RunStdioProxy(ctx context.Context, baseURL, bearerToken string) error {
	return BridgeTransports(ctx, &mcp.StdioTransport{}, NewRemoteTransport(baseURL, bearerToken))
}

// BridgeTransports connects localTransport and remoteTransport and forwards bidirectional
// MCP JSON-RPC messages until either side closes or ctx is canceled.
func BridgeTransports(ctx context.Context, localTransport, remoteTransport mcp.Transport) error {
	remoteConn, err := remoteTransport.Connect(ctx)
	if err != nil {
		return fmt.Errorf("connect remote LockAway MCP service: %w", err)
	}
	defer remoteConn.Close()

	localConn, err := localTransport.Connect(ctx)
	if err != nil {
		return fmt.Errorf("connect local MCP transport: %w", err)
	}
	defer localConn.Close()

	proxyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	forward := func(src, dst mcp.Connection, readDesc, writeDesc string) {
		for {
			msg, rErr := src.Read(proxyCtx)
			if rErr != nil {
				if errors.Is(rErr, io.EOF) || proxyCtx.Err() != nil {
					errCh <- nil
				} else {
					errCh <- fmt.Errorf("%s: %w", readDesc, rErr)
				}
				cancel()
				_ = dst.Close()
				return
			}
			if wErr := dst.Write(proxyCtx, msg); wErr != nil {
				if errors.Is(wErr, io.EOF) || proxyCtx.Err() != nil {
					errCh <- nil
				} else {
					errCh <- fmt.Errorf("%s: %w", writeDesc, wErr)
				}
				cancel()
				_ = src.Close()
				return
			}
		}
	}

	go forward(localConn, remoteConn, "read local MCP message", "forward MCP message to service")
	go forward(remoteConn, localConn, "read service MCP response", "write local MCP response")

	firstErr := <-errCh
	secondErr := <-errCh
	if firstErr != nil {
		return firstErr
	}
	return secondErr
}
