package pgserverless

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5/pgproto3"
)

// tooManyConnectionsCode is PostgreSQL's SQLSTATE for a full server; on a 503 the client shows it only in the body text (SPEC 7.2).
const tooManyConnectionsCode = "53300"

// tooManyConnections refuses a tunnel startup the way PostgreSQL refuses one past max_connections.
var tooManyConnections, _ = (&pgproto3.ErrorResponse{
	Severity:            "FATAL",
	SeverityUnlocalized: "FATAL",
	Code:                tooManyConnectionsCode,
	Message:             "too many connections",
}).Encode(nil)

// connLimit is a counting semaphore over the upstream connections a handler holds at once; nil is no limit.
type connLimit chan struct{}

func newConnLimit(n int) connLimit {
	if n <= 0 {
		return nil
	}
	return make(connLimit, n)
}

// acquire waits for a slot until ctx ends and reports whether it got one.
func (l connLimit) acquire(ctx context.Context) bool {
	if l == nil {
		return true
	}
	select {
	case l <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// tryAcquire takes a slot only if one is free.
func (l connLimit) tryAcquire() bool {
	if l == nil {
		return true
	}
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l connLimit) release() {
	if l != nil {
		<-l
	}
}

func writeTooManyConnections(w http.ResponseWriter) {
	code, severity := tooManyConnectionsCode, "FATAL"
	writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Message: "too many connections", Code: &code, Severity: &severity})
}

// WithConnectionLimit bounds the upstream connections the handler holds at once
// across POST /sql and WebSocket tunnels. A POST /sql waits for a slot until its
// query budget runs out and then answers 503, and gives the slot back once its
// connection closes, before the response is written. A tunnel takes a slot after
// its startup message and, with none free, gets a FATAL 53300 ErrorResponse as
// PostgreSQL sends past max_connections; a CancelRequest never needs one.
// Zero or less, the default, is no limit.
func WithConnectionLimit(n int) Option {
	return func(h *Handler) { h.connLimit = newConnLimit(n) }
}

// WithHTTPConnectionLimit is the net/http counterpart of WithConnectionLimit.
func WithHTTPConnectionLimit(n int) HTTPOption {
	return func(h *httpHandler) { h.connLimit = newConnLimit(n) }
}
