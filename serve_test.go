package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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
			httplog.New(testLogger(), &httplog.Config{}), &modified, statusInterval, nil)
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
	const interval = 20 * time.Millisecond

	next := notifySocket(t)
	notify := takeNotifySocket()
	var requests atomic.Uint64
	var modified atomic.Int64
	address := "127.0.0.1:9000"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runStatus(ctx, testLogger(), notify, address, requests.Load, modified.Load, interval)
	}()
	defer func() {
		cancel()
		<-done
	}()

	if state := next(5*time.Second, "STATUS="); state != "STATUS=serving on 127.0.0.1:9000 · 0 requests served · 0 modified" {
		t.Fatalf("expected the first status line, got %q", state)
	}
	// several ticks with unchanged counts tell nothing
	if dup := next(10*interval, "STATUS="); dup != "" {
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
	if dup := next(10*interval, "STATUS="); dup != "" {
		t.Errorf("expected no status while the counts are unchanged, got %q", dup)
	}

	// a notification nobody receives is logged once, however many renders try
	logs := &syncBuffer{}
	unreachable := notifier{socket: filepath.Join(t.TempDir(), "gone")}
	failingCtx, stopFailing := context.WithCancel(context.Background())
	failingDone := make(chan struct{})
	go func() {
		defer close(failingDone)
		runStatus(failingCtx, slog.New(slog.NewTextHandler(logs, nil)), unreachable, address,
			requests.Load, modified.Load, interval)
	}()
	time.Sleep(10 * interval)
	stopFailing()
	<-failingDone
	if got := strings.Count(logs.String(), "failed to tell systemd the status of the proxy"); got != 1 {
		t.Errorf("expected the failure logged once, got %d lines:\n%s", got, logs)
	}
}

// TestStatusStopsBeforeStopping covers the status line of a proxy that is told it is stopping: the
// reporter is stopped and waited for before STOPPING=1 is sent, so nothing is reported as status
// while the requests in flight drain, whatever the counts become. The drain is held open by a
// request the test keeps in flight, which is the time a reporter left running would have to send a
// line after the proxy told systemd it is stopping.
func TestStatusStopsBeforeStopping(t *testing.T) {
	const interval = 20 * time.Millisecond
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
			httplog.New(testLogger(), &httplog.Config{}), &modified, interval, nil)
	}()
	if state := next(15*time.Second, "READY"); state != "READY=1" {
		t.Fatalf("expected READY=1, got %q", state)
	}

	// a request in flight holds the drain open
	answered := make(chan error, 1)
	go func() {
		// a transport of its own: the idle connection of this client must not be another test's
		client := &http.Client{Transport: &http.Transport{}}
		resp, err := client.Get("http://" + listener.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
		answered <- err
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
	// The count changes while the drain is under way: a reporter still running would tell the new
	// line at its next tick, after the proxy told systemd it is stopping.
	modified.Store(1)
	if state := next(20*interval, "STATUS="); state != "" {
		t.Errorf("expected no status after STOPPING=1, got %q", state)
	}

	close(release)
	select {
	case err := <-answered:
		if err != nil {
			t.Fatalf("expected the client to get its answer, got error: %v", err)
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

// occupiedPort returns a port a listener already holds, so binding it fails.
func occupiedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().(*net.TCPAddr).Port
}

// freePort returns a loopback port nothing listens on, for a server a test starts itself.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// startedConfig is a configuration the proxy of a test starts with: the documented defaults
// but a listen address and a port of its own.
func startedConfig(port int) Config {
	return Config{
		Listen:             "127.0.0.1",
		Port:               port,
		Target:             "http://127.0.0.1:8000",
		LogLevel:           "INFO",
		ServedModelName:    testServedModel,
		VirtualModelPrefix: testPrefix,
	}
}

// TestRunProxyBindFailure guards the startup of the proxy: when the port it must listen on is
// taken, it fails before anything tells systemd it is ready.
func TestRunProxyBindFailure(t *testing.T) {
	next := notifySocket(t)
	logs := &syncBuffer{}
	err := runProxy(context.Background(), logs, startedConfig(occupiedPort(t)), nil)
	if err == nil {
		t.Fatal("runProxy: want the startup to fail on the bound port, got no error")
	}
	if !strings.Contains(err.Error(), "failed to start the HTTP server") {
		t.Errorf("runProxy: want the bind failure, got %v", err)
	}
	for _, state := range []string{"READY=1", "STOPPING=1"} {
		if told := next(200*time.Millisecond, state); told != "" {
			t.Errorf("systemd was told %q by a proxy that never listened", told)
		}
	}
}

// TestServeReportsModifiedRequests guards the counts the status line of the serving proxy
// reports: the requests logged and the requests rewritten are those of the proxy it serves,
// read from the counter the handlers count into.
func TestServeReportsModifiedRequests(t *testing.T) {
	const interval = 20 * time.Millisecond
	next := notifySocket(t)
	backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
	proxy := newTestProxy(t, testConfig(), backend)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{
		Handler: newServeMux(proxy.httpCli, proxy.target, proxy.cfg, proxy.profiles, proxy.virtualModels,
			proxy.limits, proxy.httplogger, proxy.logger, proxy.modifiedRequests),
		ErrorLog: log.New(&errorLog{logger: testLogger()}, "", 0),
	}
	notify := takeNotifySocket()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, testLogger(), listener, notify, server, proxy.httplogger,
			proxy.modifiedRequests, interval, nil)
	}()
	if state := next(15*time.Second, "READY"); state != "READY=1" {
		t.Fatalf("expected READY=1, got %q", state)
	}
	defer func() {
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("serve: want a clean end, got %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve: want it to return")
		}
	}()

	// One accepted request of a route that rewrites it counts, the one the status line then
	// reports.
	client := &http.Client{Transport: &http.Transport{}}
	resp, err := client.Post("http://"+listener.Addr().String()+"/v1/chat/completions",
		"application/json", strings.NewReader(`{"model":"`+testPrefix+`","messages":[]}`))
	if err != nil {
		t.Fatalf("post to the proxy: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}
	if got := proxy.modifiedRequests.Load(); got != 1 {
		t.Errorf("modified requests: want 1, got %d", got)
	}
	if state := next(5*time.Second, "1 modified"); !strings.Contains(state, "1 requests served · 1 modified") {
		t.Errorf("status: want the counts of the proxy, got %q", state)
	}
}

// TestListenAddress guards the address the proxy listens on: an IPv6 host is bracketed, and a
// host without a colon is left as it is.
func TestListenAddress(t *testing.T) {
	for _, tt := range []struct {
		listen string
		port   int
		want   string
	}{
		{listen: "0.0.0.0", port: 9000, want: "0.0.0.0:9000"},
		{listen: "127.0.0.1", port: 8080, want: "127.0.0.1:8080"},
		{listen: "::1", port: 9000, want: "[::1]:9000"},
		{listen: "::", port: 9000, want: "[::]:9000"},
		{listen: "fe80::1", port: 65535, want: "[fe80::1]:65535"},
	} {
		t.Run(tt.listen, func(t *testing.T) {
			if got := listenAddress(tt.listen, tt.port); got != tt.want {
				t.Errorf("listenAddress(%q, %d): want %q, got %q", tt.listen, tt.port, tt.want, got)
			}
		})
	}
}

// TestNewServer guards the HTTP server of the proxy: it bounds the time a client has to send
// the headers of a request and the time an idle connection is kept, and leaves the read and
// the write of a request unbounded, as LLM inference duration is client-dependent.
func TestNewServer(t *testing.T) {
	cfg := startedConfig(9000)
	server := newServer(http.NotFoundHandler(), cfg, testLogger())
	if server.Addr != "127.0.0.1:9000" {
		t.Errorf("addr: want 127.0.0.1:9000, got %q", server.Addr)
	}
	if server.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout: want 10s, got %v", server.ReadHeaderTimeout)
	}
	if server.IdleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout: want 120s, got %v", server.IdleTimeout)
	}
	if server.ReadTimeout != 0 {
		t.Errorf("ReadTimeout: want it unset, got %v", server.ReadTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Errorf("WriteTimeout: want it unset, got %v", server.WriteTimeout)
	}
	if server.ErrorLog == nil {
		t.Error("ErrorLog: want the logs of the proxy, got none")
	}
}

// TestStartupLogRedactsTarget covers the target the proxy logs at startup: a password the target URL
// carries, whatever put it there, reaches no log line, the target being logged redacted. The
// credentials a target carries reach no request either: the configuration refuses such a target, and
// one a caller hands the proxy directly is forwarded without them.
func TestStartupLogRedactsTarget(t *testing.T) {
	const (
		username = "target-user"
		password = "target-password-must-not-be-logged"
	)
	next := notifySocket(t)
	backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
	logs := &syncBuffer{}
	port := freePort(t)
	cfg := startedConfig(port)
	cfg.Target = "http://" + username + ":" + password + "@" + strings.TrimPrefix(backend.server.URL, "http://")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- runProxy(ctx, logs, cfg, nil) }()
	if state := next(15*time.Second, "READY="); state != "READY=1" {
		t.Fatalf("expected READY=1, got %q", state)
	}

	// The startup line names the target the proxy serves, redacted.
	var startup string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "starting reverse proxy server") {
			startup = line
			break
		}
	}
	if startup == "" {
		t.Fatalf("the proxy logged no startup line:\n%s", logs)
	}
	if strings.Contains(startup, password) {
		t.Errorf("the startup line repeats the password of the target:\n%s", startup)
	}
	if want := username + ":xxxxx@"; !strings.Contains(startup, want) {
		t.Errorf("the startup line: want the redacted target with %q, got:\n%s", want, startup)
	}

	// A request the proxy forwards carries no credential of the target: were the userinfo left on
	// the target URL, the HTTP client would send it as the Basic credentials of the request.
	client := &http.Client{Transport: &http.Transport{}}
	resp, err := client.Post("http://127.0.0.1:"+strconv.Itoa(port)+"/custom/path",
		"application/json", strings.NewReader(`{"model":"`+testServedModel+`"}`))
	if err != nil {
		t.Fatalf("post to the proxy: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want the backend's 200, got %d", resp.StatusCode)
	}
	received := backend.last(t)
	if got := received.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization of the backend request: want none of the target's credentials, got %q", got)
	}

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("runProxy: want a clean end, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("runProxy: want it to return")
	}
}

// secondSignalReady is what the child of TestSecondSignalTerminates prints once the proxy serves and
// a request of its own is in flight; secondSignalChildEnv marks that child.
const (
	secondSignalReady    = "second-signal-child-ready"
	secondSignalChildEnv = "DEEPSEEK41F_RP_TEST_SECOND_SIGNAL_CHILD"
)

// withoutProxyEnv returns env without the DEEPSEEK41F_RP_* variables it carries: the child process
// reads its configuration from its environment, so a value the test does not set reaches it from
// the shell that started the test unless it is taken out here.
func withoutProxyEnv(env []string) []string {
	clean := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "DEEPSEEK41F_RP_") {
			continue
		}
		clean = append(clean, entry)
	}
	return clean
}

// TestSecondSignalTerminates covers what a second SIGINT does while the proxy drains the requests in
// flight: the first signal started the graceful shutdown and replaced the signal handling it
// needed, so the second ends the process at once instead of waiting for the three minutes of the
// drain. The ordering is forced through the output of a child process: the second signal is sent to
// it only once it printed that the proxy entered the shutdown, with a request still in flight.
func TestSecondSignalTerminates(t *testing.T) {
	if os.Getenv(secondSignalChildEnv) == "1" {
		secondSignalChild(t)
		return
	}

	// The child runs this very test in a process of its own, where it serves a proxy instead of
	// driving one. Both its output and its logs come back on one pipe.
	reader, writer := io.Pipe()
	child := exec.Command(os.Args[0], "-test.run=^TestSecondSignalTerminates$", "-test.timeout=0")
	child.Env = append(withoutProxyEnv(os.Environ()), secondSignalChildEnv+"=1")
	child.Stdout, child.Stderr = writer, writer
	if err := child.Start(); err != nil {
		t.Fatalf("start the child process: %v", err)
	}
	// The child is waited for once, from the start, so that no later read of the process state
	// races with it; a test that fails before it ends finds its answer waiting in the channel.
	waited := make(chan error, 1)
	go func() { waited <- child.Wait() }()
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = writer.Close()
		<-done
	})
	lines := make(chan string, 64)
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	// waitFor returns once the child wrote a line carrying marker.
	waitFor := func(t *testing.T, marker string, timeout time.Duration) {
		t.Helper()
		expired := time.After(timeout)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("the child wrote no %q before its output ended", marker)
				}
				if strings.Contains(line, marker) {
					return
				}
			case <-expired:
				t.Fatalf("the child wrote no %q within %v", marker, timeout)
			}
		}
	}

	waitFor(t, secondSignalReady, 30*time.Second)
	if err := child.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send the first SIGINT: %v", err)
	}
	// The proxy tells systemd it is stopping, gives the default signal handling back, and logs the
	// shutdown it enters: only then is the second signal the one this test is about.
	waitFor(t, "shutting down HTTP server", 30*time.Second)

	start := time.Now()
	if err := child.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send the second SIGINT: %v", err)
	}
	select {
	case err := <-waited:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("the child took %v to end after the second signal, want at most 5s", elapsed)
		}
		// The proxy ends itself on the second signal, rather than letting the signal end it: a
		// process that is the container's PID 1 is not ended by a signal whose disposition is the
		// default one, which Linux discards. It exits with 128+signal, as a shell reports it.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("want the child ended by the second signal, got %v", err)
		}
		if code, want := exitErr.ExitCode(), 128+int(syscall.SIGINT); code != want {
			t.Errorf("want the child to exit with %d (128+SIGINT), got %d (%v)", want, code, exitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the child is still draining 5s after the second SIGINT")
	}
}

// secondSignalChild serves a proxy whose backend never answers, sends it one request of its own, and
// blocks: it is the process the parent test signals, and it never returns.
func secondSignalChild(t *testing.T) {
	// The backend answers nothing: the request in flight holds the graceful shutdown for as long as
	// it takes, which is what the second signal has to cut short.
	inFlight := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-release
	}))
	defer backend.Close()

	// The command line of the proxy, as a person starts it: the signal handling it installs is the
	// one under test.
	port := freePort(t)
	cmd := command(os.Stderr, os.LookupEnv)
	go func() {
		if err := cmd.Run(context.Background(), []string{"deepseek-41f-rp",
			"--listen", "127.0.0.1",
			"--port", strconv.Itoa(port),
			"--target", backend.URL,
			"--served-model", testServedModel,
		}); err != nil {
			t.Logf("the proxy stopped: %v", err)
		}
	}()

	// client is a transport of its own, so that no idle connection of another request is reused.
	client := &http.Client{Transport: &http.Transport{}}
	proxyURL := "http://127.0.0.1:" + strconv.Itoa(port)
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := client.Get(proxyURL + "/health")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the proxy never answered its health check: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	go func() {
		resp, err := client.Post(proxyURL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"`+testPrefix+`","messages":[]}`))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-inFlight:
	case <-time.After(15 * time.Second):
		t.Fatal("the request never reached the backend")
	}
	fmt.Println(secondSignalReady)
	// The parent's signals end this process; nothing else does.
	select {}
}
