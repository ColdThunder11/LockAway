//go:build windows

package sdk

import (
	"context"
	"net"

	winio "github.com/Microsoft/go-winio"

	"github.com/coldthunder11/lockaway/pkg/netpipe"
)

func resolveEndpointTransport(rawEndpoint string) (baseURL string, dialCtx func(context.Context, string, string) (net.Conn, error), isPipe bool) {
	if pipePath, ok := netpipe.NormalizePipePath(rawEndpoint); ok {
		return "http://lockaway.pipe", func(ctx context.Context, _, _ string) (net.Conn, error) {
			return winio.DialPipeContext(ctx, pipePath)
		}, true
	}
	return rawEndpoint, nil, false
}
