package spindle

import (
	"net/http"

	"github.com/alyraffauf/thimble/internal/netpolicy"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

const defaultMaxResponseBytes int64 = 8 << 20

// ErrDestinationBlocked indicates a Spindle target resolved to a disallowed
// non-public network address or insecure scheme, or attempted a redirect.
var ErrDestinationBlocked = netpolicy.ErrDestinationBlocked

// ErrResponseTooLarge indicates a Spindle HTTP response exceeded the configured byte ceiling.
var ErrResponseTooLarge = xrpcclient.ErrResponseTooLarge

// buildHTTPClient returns the policy-enforcing HTTP client used for both XRPC
// queries and WebSocket log subscriptions. Response size limits are applied
// per request by the XRPC client and per message by the WebSocket reader.
func buildHTTPClient(opts Options) *http.Client {
	return netpolicy.NewHTTPClient(opts.HTTPClient, opts.AllowPrivateDestinations)
}
