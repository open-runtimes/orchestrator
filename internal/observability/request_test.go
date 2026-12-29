package observability

import (
	"strings"
	"testing"
)

func TestValidRequestID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		"":                          false,
		"abc-123":                   true,
		"0f3c.req:1_a":              true,
		"has space":                 false,
		"new\nline":                 false,
		"semi;colon":                false,
		strings.Repeat("a", 128):    true,
		strings.Repeat("a", 129):    false,
		"4bf92f3577b34da6a3ce929d0": true,
	} {
		if got := ValidRequestID(id); got != want {
			t.Errorf("ValidRequestID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestNewRequestID(t *testing.T) {
	t.Parallel()
	a, b := NewRequestID(), NewRequestID()
	if a == b {
		t.Fatalf("two IDs collided: %s", a)
	}
	if !ValidRequestID(a) {
		t.Fatalf("generated ID %q is not valid", a)
	}
}

func TestRequestIDContext(t *testing.T) {
	t.Parallel()
	if got := RequestID(t.Context()); got != "" {
		t.Fatalf("empty context: got %q", got)
	}
	if got := RequestID(WithRequestID(t.Context(), "req-1")); got != "req-1" {
		t.Fatalf("got %q, want req-1", got)
	}
}

func TestTraceID(t *testing.T) {
	t.Parallel()
	for header, want := range map[string]string{
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01":   "4bf92f3577b34da6a3ce929d0e0e4736",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01":   "",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-not-a-parent-zz":       "",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01":   "",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-zz":   "",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-x": "",
		"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-x": "4bf92f3577b34da6a3ce929d0e0e4736",
		"0g-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01":   "",
		"":        "",
		"garbage": "",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01":  "",
		"00-4bf92f3577b34da6a3ce929d0e0e473z-00f067aa0ba902b7-01":  "",
		"00-4bf92f3577b34da6a3ce929d0e0e47-00f067aa0ba902b7-01":    "",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01":  "",
		" 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01": "4bf92f3577b34da6a3ce929d0e0e4736",
	} {
		if got := TraceID(header); got != want {
			t.Errorf("TraceID(%q) = %q, want %q", header, got, want)
		}
	}
}
