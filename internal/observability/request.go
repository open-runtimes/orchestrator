package observability

import (
	"context"
	"crypto/rand"
	"regexp"
	"strings"
)

// RequestIDHeader carries a request's correlation ID. A caller may set it so
// its own logs and ours share one key; the API echoes it on every response.
const RequestIDHeader = "X-Request-Id"

// requestIDPattern bounds what a caller-supplied ID may contain: it lands in
// logs, a Kubernetes annotation and a Docker label, so it stays short and
// free of whitespace and control characters.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ValidRequestID reports whether id can be used as given.
func ValidRequestID(id string) bool {
	return requestIDPattern.MatchString(id)
}

// NewRequestID returns a fresh random request ID.
func NewRequestID() string {
	return strings.ToLower(rand.Text())
}

type requestIDKey struct{}

// WithRequestID returns ctx carrying id.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request ID ctx carries, or "" when it has none.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// TraceID returns the trace ID from a W3C traceparent header
// ("<2 hex version>-<32 hex trace id>-<16 hex parent id>-<2 hex flags>"), or
// "" when the header is missing or malformed. Version 00 has exactly those
// four fields; a later version may append more, which are ignored. Version
// ff, and all-zero trace or parent IDs, are invalid. It is only read for
// logging: the service records no spans, so the value is never propagated.
func TraceID(traceparent string) string {
	parts := strings.Split(strings.TrimSpace(traceparent), "-")
	if len(parts) < 4 {
		return ""
	}
	version, traceID, parentID, flags := parts[0], parts[1], parts[2], parts[3]
	if !isHex(version, 2) || version == "ff" || (version == "00" && len(parts) != 4) {
		return ""
	}
	if !isHex(traceID, 32) || !isHex(parentID, 16) || !isHex(flags, 2) {
		return ""
	}
	if strings.Trim(traceID, "0") == "" || strings.Trim(parentID, "0") == "" {
		return ""
	}
	return traceID
}

// isHex reports whether s is exactly n lowercase hex digits, as W3C trace
// context requires.
func isHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}
