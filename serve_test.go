package main

import (
	"context"
	"log"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hekmon/httplog/v3"
)

// TestServeLifecycle guards the lifecycle of a serving proxy: it tells systemd it is ready once the
// listener accepts, serves, tells it it is stopping as soon as it is signaled, waits for the
// requests in flight to end before returning, and returns cleanly.
func TestServeLifecycle(t *testing.T) {
	next := notifySocket(t)
	notify := takeNotifySocket()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	started := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		}),
		ErrorLog: log.New(&errorLog{logger: testLogger()}, "", 0),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var modified atomic.Int64
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, testLogger(), listener, notify, server,
			httplog.New(testLogger(), &httplog.Config{}), &modified)
	}()
	if state := next(15*time.Second, "READY"); state != "READY=1" {
		t.Fatalf("expected READY=1, got %q", state)
	}

	type answer struct {
		status int
		err    error
	}
	answers := make(chan answer, 1)
	go func() {
		// a transport of its own: the idle connection of this client must not be another test's
		client := &http.Client{Transport: &http.Transport{}}
		resp, err := client.Get("http://" + listener.Addr().String() + "/")
		if err != nil {
			answers <- answer{err: err}
			return
		}
		_ = resp.Body.Close()
		answers <- answer{status: resp.StatusCode}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("expected the request to reach the handler")
	}

	cancel()
	if state := next(5*time.Second, "STOPPING"); state != "STOPPING=1" {
		t.Fatalf("expected STOPPING=1, got %q", state)
	}
	// Shutdown waits for the request in flight: serve must not return while it is blocked
	select {
	case err := <-served:
		t.Fatalf("expected serve to wait for the request in flight, returned %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case got := <-answers:
		if got.err != nil {
			t.Fatalf("expected the client to get its answer, got error: %v", got.err)
		}
		if got.status != http.StatusOK {
			t.Errorf("expected 200, got %d", got.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expected the client to get its answer")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("expected serve to return nil, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expected serve to return")
	}
}

// TestStatusNotifications guards the status systemd shows of the proxy: the first line is sent at
// once, unchanged lines are not sent again, a changed count is told, and a failure to tell is
// logged once, until a notification succeeds again.
func TestStatusNotifications(t *testing.T) {
	interval := statusInterval
	statusInterval = 20 * time.Millisecond
	t.Cleanup(func() { statusInterval = interval })

	next := notifySocket(t)
	notify := takeNotifySocket()
	var requests atomic.Uint64
	var modified atomic.Int64
	address := "127.0.0.1:9000"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runStatus(ctx, testLogger(), notify, address, requests.Load, modified.Load)
	}()
	defer func() {
		cancel()
		<-done
	}()

	if state := next(5*time.Second, "STATUS="); state != "STATUS=serving on 127.0.0.1:9000 · 0 requests served · 0 modified" {
		t.Fatalf("expected the first status line, got %q", state)
	}
	// several ticks with unchanged counts tell nothing
	if dup := next(10*statusInterval, "STATUS="); dup != "" {
		t.Errorf("expected no status while the counts are unchanged, got %q", dup)
	}
	// a changed count is told
	requests.Store(3)
	if state := next(5*time.Second, "STATUS="); state != "STATUS=serving on 127.0.0.1:9000 · 3 requests served · 0 modified" {
		t.Errorf("expected the new request count, got %q", state)
	}
	modified.Store(2)
	if state := next(5*time.Second, "STATUS="); state != "STATUS=serving on 127.0.0.1:9000 · 3 requests served · 2 modified" {
		t.Errorf("expected the new modified count, got %q", state)
	}
	if dup := next(10*statusInterval, "STATUS="); dup != "" {
		t.Errorf("expected no status while the counts are unchanged, got %q", dup)
	}

	// a notification nobody receives is logged once, however many renders try
	logs := &syncBuffer{}
	unreachable := notifier{socket: filepath.Join(t.TempDir(), "gone")}
	failingCtx, stopFailing := context.WithCancel(context.Background())
	failingDone := make(chan struct{})
	go func() {
		defer close(failingDone)
		runStatus(failingCtx, slog.New(slog.NewTextHandler(logs, nil)), unreachable, address, requests.Load, modified.Load)
	}()
	time.Sleep(10 * statusInterval)
	stopFailing()
	<-failingDone
	if got := strings.Count(logs.String(), "failed to tell systemd the status of the proxy"); got != 1 {
		t.Errorf("expected the failure logged once, got %d lines:\n%s", got, logs)
	}
}
