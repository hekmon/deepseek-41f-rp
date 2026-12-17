package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// notifySocket plays the service manager: it listens on a unixgram socket, names it in
// NOTIFY_SOCKET, and returns a function returning the next notification containing part, the
// others being dropped, or "" if none comes within wait.
func notifySocket(t *testing.T) func(wait time.Duration, part string) string {
	t.Helper()
	// Not t.TempDir, named after the test: macOS limits the path of a socket to 104 bytes, which its
	// temporary directory and the name of a subtest go over.
	dir, err := os.MkdirTemp("", "rp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	return func(wait time.Duration, part string) string {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return ""
			}
			if state := string(buf[:n]); strings.Contains(state, part) {
				return state
			}
		}
	}
}

// TestNotifier guards what the proxy tells systemd: the socket systemd named in NOTIFY_SOCKET is
// taken out of the environment, before anything inherits it, and a state reaches it as one
// datagram. A proxy without a socket tells nothing and fails on nothing; a socket nobody listens
// on is an error.
func TestNotifier(t *testing.T) {
	next := notifySocket(t)
	n := takeNotifySocket()
	if _, set := os.LookupEnv("NOTIFY_SOCKET"); set {
		t.Error("expected NOTIFY_SOCKET removed from the environment")
	}
	if err := n.notify("READY=1"); err != nil {
		t.Fatalf("expected READY=1 told, got error: %v", err)
	}
	if state := next(time.Second, "READY"); state != "READY=1" {
		t.Errorf("expected READY=1, got %q", state)
	}
	if err := (notifier{}).notify("READY=1"); err != nil {
		t.Errorf("expected telling nothing to fail on nothing, got %v", err)
	}
	if err := (notifier{socket: filepath.Join(t.TempDir(), "gone")}).notify("READY=1"); err == nil {
		t.Error("expected an error for a socket nobody listens on")
	}
}
