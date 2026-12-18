package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// TestReadBodyStatusCode covers the status of a client request body the proxy could not read: a body
// over the limit is the 413 of a server refusing it, and a body that could not be read at all —
// one cutting short before the length it declared, or a connection dropped mid-body — is the 400
// of a request the client sent wrong. What a failure to read a backend answer is answered with
// belongs to the code that reads it, and TestBackendTransportFailure covers those 500s and 502s.
func TestReadBodyStatusCode(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want int
	}{
		{name: "over the limit", err: &http.MaxBytesError{Limit: 100}, want: http.StatusRequestEntityTooLarge},
		{name: "cut short", err: io.ErrUnexpectedEOF, want: http.StatusBadRequest},
		{name: "another read failure", err: errors.New("random"), want: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := readBodyStatusCode(tt.err); got != tt.want {
				t.Errorf("readBodyStatusCode(%v): want %d, got %d", tt.err, tt.want, got)
			}
		})
	}

	// The limit error counts wherever it is wrapped: the reader below the proxy wraps what it
	// reports as a reader of net/http does.
	wrapped := fmt.Errorf("read body: %w", &http.MaxBytesError{Limit: 100})
	if got := readBodyStatusCode(wrapped); got != http.StatusRequestEntityTooLarge {
		t.Errorf("readBodyStatusCode(%v): want %d, got %d", wrapped, http.StatusRequestEntityTooLarge, got)
	}
}
