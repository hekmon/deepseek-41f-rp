package main

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// otherTransport is an http.RoundTripper that is not an *http.Transport.
type otherTransport struct{}

func (otherTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not expected to forward anything")
}

// TestHTTPClient guards the HTTP client forwarding the requests to the backend: its transport is a
// clone of the default one, keeping the defaults of the process (proxy from the environment, dial
// and handshake timeouts, expect-continue timeout, idle connections, HTTP/2 attempt), with no
// global timeout. A default transport replaced by another RoundTripper is refused.
func TestHTTPClient(t *testing.T) {
	client, err := newHTTPClientFrom(http.DefaultTransport)
	if err != nil {
		t.Fatalf("expected a client from the default transport, got error: %v", err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected an *http.Transport, got %T", client.Transport)
	}
	if transport == http.DefaultTransport {
		t.Error("expected a clone of the default transport, got the default transport itself")
	}
	if transport.Proxy == nil {
		t.Error("expected the proxy from the environment kept")
	}
	if transport.DialContext == nil {
		t.Error("expected a dialer kept")
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("expected a TLS handshake timeout of 10s, got %v", transport.TLSHandshakeTimeout)
	}
	if transport.ExpectContinueTimeout != time.Second {
		t.Errorf("expected an expect-continue timeout of 1s, got %v", transport.ExpectContinueTimeout)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Error("expected the HTTP/2 attempt kept")
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Errorf("expected an idle connection timeout of 90s, got %v", transport.IdleConnTimeout)
	}
	if client.Timeout != 0 {
		t.Errorf("expected no timeout, got %v", client.Timeout)
	}
	// two clients do not share their connections
	other, err := newHTTPClientFrom(http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	if other.Transport.(*http.Transport) == transport {
		t.Error("expected each client its own transport")
	}

	// the client the proxy builds from the default transport of the process
	if _, err := newHTTPClient(); err != nil {
		t.Errorf("expected a client, got error: %v", err)
	}
	// a default transport that is not an *http.Transport: a bare http.Transport would lose its
	// defaults, so the proxy refuses to start
	if _, err := newHTTPClientFrom(otherTransport{}); err == nil {
		t.Error("expected an error for a default transport replaced by another RoundTripper")
	}
}
