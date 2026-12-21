package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// logFile returns a file for logs, and the JOURNAL_STREAM naming it.
func logFile(t *testing.T) (*os.File, string) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "logs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	return file, fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

// readLogs returns what was written to file.
func readLogs(t *testing.T, file *os.File) string {
	t.Helper()
	content, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// syncBuffer is a buffer a goroutine may write to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestLogsToJournal guards the lines the proxy writes to the journal: the priority of each level as
// a prefix journald parses, and neither the time nor the level, which the journal records itself.
// Attributes and groups are kept, a group's own level and time attributes included, and the
// handlers derived with attributes share the prefix of the record they write.
func TestLogsToJournal(t *testing.T) {
	file, stream := logFile(t)
	t.Setenv("JOURNAL_STREAM", stream)
	logger := slog.New(newLogHandler(file, slog.LevelDebug))
	logger.Debug("debug", "a", 1)
	logger.Info("info")
	logger.Warn("warning")
	logger.Error("error")
	logger.Log(t.Context(), slog.LevelInfo+2, "notice")
	logger.With("session", "s").WithGroup("g").Warn("grouped", "level", "x", "time", "y")
	expected := "<7>msg=debug a=1\n" +
		"<6>msg=info\n" +
		"<4>msg=warning\n" +
		"<3>msg=error\n" +
		"<6>msg=notice\n" +
		"<4>msg=grouped session=s g.level=x g.time=y\n"
	if got := readLogs(t, file); got != expected {
		t.Errorf("expected\n%s\ngot\n%s", expected, got)
	}
}

// TestExitErrorToJournal guards that the error the proxy exits with, printed outside its logs, is
// an error in the journal, and a plain line elsewhere.
func TestExitErrorToJournal(t *testing.T) {
	file, stream := logFile(t)
	t.Setenv("JOURNAL_STREAM", stream)
	printExitError(file, errors.New("failed"))
	other, _ := logFile(t)
	printExitError(other, errors.New("failed"))
	if journal, plain := readLogs(t, file), readLogs(t, other); journal != "<3>deepseek-41f-rp: failed\n" ||
		plain != "deepseek-41f-rp: failed\n" {
		t.Errorf("expected a line with the priority of an error in the journal only, got %q and %q", journal, plain)
	}
}

// unsetJournalStream removes JOURNAL_STREAM for the rest of the test, as a process started by hand
// has it. t.Setenv cannot, so the variable is unset here after the call that records the value to
// restore when the test ends.
func unsetJournalStream(t *testing.T) {
	t.Helper()
	t.Setenv("JOURNAL_STREAM", "")
	if err := os.Unsetenv("JOURNAL_STREAM"); err != nil {
		t.Fatalf("unset JOURNAL_STREAM: %v", err)
	}
}

// TestLogsOutsideJournal guards that the journal format is only used for the stream JOURNAL_STREAM
// names: another output of a service (StandardError=file:...), a command started from a service, or
// a proxy started by hand gets plain text lines, with their time and level.
func TestLogsOutsideJournal(t *testing.T) {
	file, _ := logFile(t)
	_, otherStream := logFile(t)
	t.Setenv("JOURNAL_STREAM", otherStream)
	slog.New(newLogHandler(file, slog.LevelInfo)).Warn("warning")
	if got := readLogs(t, file); !strings.HasPrefix(got, "time=") || !strings.Contains(got, " level=WARN msg=warning\n") {
		t.Errorf("expected a text line with its time and level for another stream, got %q", got)
	}
	hand, _ := logFile(t)
	unsetJournalStream(t)
	if _, set := os.LookupEnv("JOURNAL_STREAM"); set {
		t.Fatal("expected JOURNAL_STREAM removed from the environment")
	}
	slog.New(newLogHandler(hand, slog.LevelInfo)).Warn("warning")
	if got := readLogs(t, hand); !strings.HasPrefix(got, "time=") || !strings.Contains(got, " level=WARN msg=warning\n") {
		t.Errorf("expected a text line with its time and level without JOURNAL_STREAM, got %q", got)
	}
}

// TestCompleteBodyDump guards the body dumps of the COMPLETE log level: the request and
// response bodies up to maxLoggedBodyBytes are logged, a larger body is served as usual with
// none of its bytes in the logs, and no body reaches the logs at a lower level.
func TestCompleteBodyDump(t *testing.T) {
	// The markers carry no quote nor newline, so they survive the quoting of a text line.
	const (
		requestMarker  = "a prompt only the dump may show"
		responseMarker = "a response only the dump may show"
	)
	// dump serves one POST through the request logger of the proxy at level, and returns the logs
	// it wrote, the status the client got and the length of the request body the handler read.
	dump := func(t *testing.T, level slog.Level, requestBody, responseBody string) (string, int, int) {
		t.Helper()
		logs, _ := logFile(t)
		read := 0
		handler := newHTTPLogger(slog.New(newLogHandler(logs, level))).LogFunc(
			func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("the handler could not read the request body: %v", err)
				}
				read = len(body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, responseBody)
			})
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(requestBody)))
		return readLogs(t, logs), rec.Code, read
	}
	smallRequest := `{"model":"deepseek41f","messages":[{"role":"user","content":"` + requestMarker + `"}]}`
	smallResponse := `{"id":"cmpl-1","content":"` + responseMarker + `"}`
	// a body one byte over the cap, the marker at its head
	largeRequest := `{"prompt":"` + requestMarker + `"` + strings.Repeat(" ", maxLoggedBodyBytes) + `}`
	largeResponse := `{"content":"` + responseMarker + `"` + strings.Repeat(" ", maxLoggedBodyBytes) + `}`

	t.Run("the bodies are dumped at COMPLETE", func(t *testing.T) {
		logs, status, read := dump(t, COMPLETE, smallRequest, smallResponse)
		if status != http.StatusOK {
			t.Errorf("expected the request served, got status %d", status)
		}
		if read != len(smallRequest) {
			t.Errorf("expected the handler to read the whole request, read %d of %d bytes", read, len(smallRequest))
		}
		for _, want := range []string{requestMarker, responseMarker} {
			if !strings.Contains(logs, want) {
				t.Errorf("expected %q in the logs, got:\n%s", want, logs)
			}
		}
	})

	t.Run("a body over the cap is served, and its bytes stay out of the logs", func(t *testing.T) {
		logs, status, read := dump(t, COMPLETE, largeRequest, largeResponse)
		if status != http.StatusOK {
			t.Errorf("expected the request served, got status %d", status)
		}
		if read != len(largeRequest) {
			t.Errorf("expected the handler to read the whole request, read %d of %d bytes", read, len(largeRequest))
		}
		for _, unwanted := range []string{requestMarker, responseMarker} {
			if strings.Contains(logs, unwanted) {
				t.Errorf("expected %q left out of the logs, got:\n%s", unwanted, logs)
			}
		}
	})

	t.Run("the bodies stay out of the logs below COMPLETE", func(t *testing.T) {
		logs, status, read := dump(t, slog.LevelDebug, smallRequest, smallResponse)
		if status != http.StatusOK || read != len(smallRequest) {
			t.Errorf("expected the request served, got status %d and %d bytes read", status, read)
		}
		// The request logger writes the request it saw and how it answered it. The fields, not
		// the wording of the lines, are what this asserts: the request the test sent was
		// logged with its method, path and status.
		for _, want := range []string{"method=POST", "URI=/v1/chat/completions", "response_code=200"} {
			if !strings.Contains(logs, want) {
				t.Errorf("expected the request logged with %q, got:\n%s", want, logs)
			}
		}
		for _, unwanted := range []string{requestMarker, responseMarker} {
			if strings.Contains(logs, unwanted) {
				t.Errorf("expected %q left out of the logs, got:\n%s", unwanted, logs)
			}
		}
	})
}

// TestRewrittenRequestBodyLog guards the rewritten request body the four mutating routes log:
// no body at DEBUG, the body itself at COMPLETE up to maxLoggedBodyBytes, and only its size
// beyond that.
func TestRewrittenRequestBodyLog(t *testing.T) {
	// The marker carries no quote nor newline, so it survives the quoting of a text line.
	const marker = "a conversation only the rewritten body dump may show"
	// padding pushes the rewritten body past the cap
	padding := strings.Repeat("x", maxLoggedBodyBytes+1)
	requests := map[string]func(padding string) string{
		"chat completions": func(padding string) string {
			return `{"model":"` + testPrefix + `","messages":[{"role":"user","content":"` + marker + padding + `"}]}`
		},
		"responses": func(padding string) string {
			return `{"model":"` + testPrefix + `","input":"` + marker + padding + `"}`
		},
		"completions": func(padding string) string {
			return `{"model":"` + testPrefix + `","prompt":"` + marker + padding + `"}`
		},
		"tokenize": func(padding string) string {
			return `{"model":"` + testPrefix + `","messages":[{"role":"user","content":"` + marker + padding + `"}]}`
		},
	}

	for _, route := range jsonRoutes() {
		body, covered := requests[route.name]
		if !covered {
			t.Fatalf("the route %q has no request body of its own here", route.name)
		}
		drive := func(t *testing.T, level slog.Level, padding string) string {
			t.Helper()
			logs := &syncBuffer{}
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`).logsTo(logs, level)
			rec := proxy.postRaw(t, route.handler(proxy), route.path, body(padding))
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			return logs.String()
		}

		t.Run(route.name+"/DEBUG logs no body", func(t *testing.T) {
			logs := drive(t, slog.LevelDebug, "")
			if strings.Contains(logs, marker) {
				t.Errorf("logs at DEBUG: want no body, got:\n%s", logs)
			}
			if strings.Contains(logs, "rewritten request body") {
				t.Errorf("logs at DEBUG: want no rewritten body line, got:\n%s", logs)
			}
		})

		t.Run(route.name+"/COMPLETE logs the body within the cap", func(t *testing.T) {
			logs := drive(t, COMPLETE, "")
			for _, want := range []string{"level=DEBUG-4", `msg="rewritten request body"`, marker} {
				if !strings.Contains(logs, want) {
					t.Errorf("logs at COMPLETE: want %q, got:\n%s", want, logs)
				}
			}
		})

		t.Run(route.name+"/COMPLETE logs no body over the cap", func(t *testing.T) {
			logs := drive(t, COMPLETE, padding)
			if strings.Contains(logs, marker) {
				t.Errorf("logs at COMPLETE over the cap: want none of the body, got:\n%s", logs)
			}
			for _, want := range []string{
				`msg="rewritten request body skipped"`,
				"max_logged_body_bytes=" + strconv.Itoa(maxLoggedBodyBytes),
			} {
				if !strings.Contains(logs, want) {
					t.Errorf("logs at COMPLETE over the cap: want %q, got:\n%s", want, logs)
				}
			}
		})
	}
}

// TestLoggedBodyLimitConstant pins the largest body the COMPLETE log level dumps: the 64 KiB the
// startup warning and the README name.
func TestLoggedBodyLimitConstant(t *testing.T) {
	if maxLoggedBodyBytes != 64*1024 {
		t.Errorf("the logged body limit: want 64 KiB (%d bytes), got %d bytes", 64*1024, maxLoggedBodyBytes)
	}
}

// TestCompleteLogLevelWarning guards the warning the proxy logs at startup when the COMPLETE log
// level is enabled: every spelling the level parses from warns, and no other level does.
func TestCompleteLogLevelWarning(t *testing.T) {
	for _, tt := range []struct {
		level string
		warns bool
	}{
		{level: "COMPLETE", warns: true},
		{level: "complete", warns: true},
		{level: "Complete", warns: true},
		{level: "DEBUG", warns: false},
		{level: "INFO", warns: false},
		{level: "WARN", warns: false},
		{level: "ERROR", warns: false},
		{level: "info", warns: false},
		{level: "unknown", warns: false},
	} {
		t.Run(tt.level, func(t *testing.T) {
			logs := &syncBuffer{}
			cfg := testConfig()
			cfg.Listen = "127.0.0.1"
			// a port another listener holds: the startup fails at the bind, after the warning
			cfg.Port = occupiedPort(t)
			cfg.Target = "http://127.0.0.1:8000"
			cfg.LogLevel = tt.level
			if err := runProxy(context.Background(), logs, cfg, nil); err == nil {
				t.Fatal("runProxy: want the startup to fail on the bound port, got no error")
			}
			if got := strings.Contains(logs.String(), "COMPLETE log level enabled"); got != tt.warns {
				t.Errorf("COMPLETE warning: want %v, got %v in:\n%s", tt.warns, got, logs)
			}
			if !tt.warns {
				return
			}
			// The size the warning names is the one the proxy logs bodies up to: a warning
			// that drifted from the limit would be read as a promise the proxy does not keep.
			limit := strconv.Itoa(maxLoggedBodyBytes/1024) + " KiB"
			for _, want := range []string{
				"request header values outside the sanitized list",
				"original request, rewritten request and response bodies up to " + limit,
				"log_level=" + tt.level,
				"max_logged_body_bytes=" + strconv.Itoa(maxLoggedBodyBytes),
			} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("the warning: want %q in:\n%s", want, logs)
				}
			}
		})
	}
}

// TestHandlerLogEvents guards the lines the handlers write: the message, the level and the
// fields a reader of the logs acts on.
func TestHandlerLogEvents(t *testing.T) {
	// hasLine fails unless one line of the logs carries every part wanted.
	hasLine := func(t *testing.T, logs *syncBuffer, parts ...string) {
		t.Helper()
		for line := range strings.SplitSeq(logs.String(), "\n") {
			missing := false
			for _, part := range parts {
				if !strings.Contains(line, part) {
					missing = true
					break
				}
			}
			if !missing {
				return
			}
		}
		t.Errorf("logs: want a line with %v, got:\n%s", parts, logs)
	}
	loggingProxy := func(t *testing.T, respond func(http.ResponseWriter)) (*testProxy, *syncBuffer) {
		t.Helper()
		logs := &syncBuffer{}
		return newTestProxy(t, testConfig(), newTestBackend(t, respond)).logsTo(logs, slog.LevelDebug), logs
	}

	t.Run("chat completions", func(t *testing.T) {
		responseBody := `{"id":"1","model":"` + testServedModel + `"}`
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, responseBody, nil))
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=INFO", `msg="model matched"`,
			"virtual_model="+testPrefix, "served_model="+testServedModel, "stream=false")
		hasLine(t, logs, "level=DEBUG", `msg="applied sampling default"`,
			"member=temperature", "old_value=<nil>", "new_value=1")
		hasLine(t, logs, "level=DEBUG", `msg="applied sampling default"`,
			"member=top_p", "old_value=<nil>", "new_value=1")
		hasLine(t, logs, "level=DEBUG", `msg="fixing model name in response"`,
			"original="+testServedModel, "replacement="+testPrefix)
	})

	t.Run("chat completions streaming", func(t *testing.T) {
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}, "stream": true})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=INFO", `msg="model matched"`,
			"virtual_model="+testPrefix, "served_model="+testServedModel, "stream=true")
	})

	t.Run("responses", func(t *testing.T) {
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
		rec := proxy.post(t, proxy.responses(), "/v1/responses",
			map[string]any{"model": testPrefix + "-thinking-low", "input": "hello"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=INFO", `msg="model matched"`,
			"virtual_model="+testPrefix+"-thinking-low", "served_model="+testServedModel, "stream=false")
		hasLine(t, logs, "level=DEBUG", `msg="applied sampling default"`, "member=temperature")
	})

	t.Run("completions", func(t *testing.T) {
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
		rec := proxy.post(t, proxy.completions(), "/v1/completions",
			map[string]any{"model": testPrefix + "-instruct", "prompt": "hello"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=INFO", `msg="legacy completions model matched"`,
			"virtual_model="+testPrefix+"-instruct", "served_model="+testServedModel)
		// no sampling member is set on this route
		if strings.Contains(logs.String(), "applied sampling default") {
			t.Errorf("logs: want no sampling default on /v1/completions, got:\n%s", logs)
		}
	})

	t.Run("tokenize", func(t *testing.T) {
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, `{"count":1}`, nil))
		if rec := proxy.post(t, proxy.tokenize(), "/tokenize",
			map[string]any{"prompt": "hello"}); rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=DEBUG",
			`msg="tokenize request received without a model name, naming the served model"`,
			"served_model="+testServedModel)

		proxy, logs = loggingProxy(t, jsonResponder(http.StatusOK, `{"count":1}`, nil))
		if rec := proxy.post(t, proxy.tokenize(), "/tokenize",
			map[string]any{"model": testPrefix, "messages": []any{}}); rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=DEBUG",
			`msg="tokenize request received with a valid virtual model name"`,
			"virtual_model="+testPrefix, "served_model="+testServedModel)
	})

	// A request the client sent wrong is refused by the proxy, and its own logs keep the error
	// level for its own failures: the client's mistake is a warning, which journald colours and
	// filters apart from the errors of the service.
	t.Run("a request the client sent wrong is a warning", func(t *testing.T) {
		for _, tt := range []struct {
			name     string
			path     string
			body     string
			limit    int64
			wantCode int
			wantLog  []string
			// wantNoLog holds parts no line of the logs may carry: a line carrying one of
			// them says something the line already says in another field.
			wantNoLog []string
		}{
			{
				name:     "a body over the limit",
				path:     "/v1/chat/completions",
				body:     `{"model":"` + testPrefix + `","messages":[]}`,
				limit:    8,
				wantCode: http.StatusRequestEntityTooLarge,
				wantLog:  []string{"level=WARN", `msg="failed to read body"`},
			},
			{
				name:     "a body that is not a JSON object",
				path:     "/v1/chat/completions",
				body:     `{"model":`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="failed to parse body as a JSON object"`},
			},
			{
				name:     "the served model name itself",
				path:     "/v1/completions",
				body:     `{"model":"` + testServedModel + `","prompt":"hello"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="unsupported model"`, "model=" + testServedModel},
			},
			{
				name:     "a reasoning effort the proxy cannot read",
				path:     "/v1/chat/completions",
				body:     `{"model":"` + testPrefix + `","messages":[],"reasoning_effort":"bogus"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="invalid reasoning effort"`},
			},
			{
				name:     "a chat_template_kwargs the proxy cannot read",
				path:     "/v1/chat/completions",
				body:     `{"model":"` + testPrefix + `","messages":[],"chat_template_kwargs":"not-an-object"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="invalid chat_template_kwargs"`},
			},
			{
				name:     "a chat_template_kwargs the proxy cannot read on responses",
				path:     "/v1/responses",
				body:     `{"model":"` + testPrefix + `","input":"hello","chat_template_kwargs":"not-an-object"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="invalid chat_template_kwargs"`},
			},
			{
				name:     "a chat_template_kwargs the proxy cannot read on tokenize",
				path:     "/tokenize",
				body:     `{"model":"` + testPrefix + `","messages":[],"chat_template_kwargs":"not-an-object"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="invalid chat_template_kwargs"`},
			},
			{
				name:     "the served model name itself on tokenize",
				path:     "/tokenize",
				body:     `{"model":"` + testServedModel + `","prompt":"hello"}`,
				wantCode: http.StatusBadRequest,
				// The refusal names the served model in the one field the completion routes
				// name it in, and carries no second copy of the same name.
				wantLog:   []string{"level=WARN", `msg="unsupported model"`, "model=" + testServedModel},
				wantNoLog: []string{"requested_model="},
			},
			{
				name:     "a model that is not a JSON string on tokenize",
				path:     "/tokenize",
				body:     `{"model":42,"prompt":"hello"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="tokenize request received with a non-string model name"`},
			},
			{
				name:     "a missing model on chat completions",
				path:     "/v1/chat/completions",
				body:     `{"messages":[]}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="missing or invalid model in request body"`},
			},
			{
				name:     "a model that is not a JSON string on responses",
				path:     "/v1/responses",
				body:     `{"model":42,"input":"hello"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="missing or invalid model in request body"`},
			},
			{
				name:     "an empty model on completions",
				path:     "/v1/completions",
				body:     `{"model":"","prompt":"hello"}`,
				wantCode: http.StatusBadRequest,
				wantLog:  []string{"level=WARN", `msg="missing or invalid model in request body"`},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				proxy, logs := loggingProxy(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
				if tt.limit > 0 {
					proxy.limits.request = tt.limit
				}
				rec := proxy.postRaw(t, proxy.mux(), tt.path, tt.body)
				if rec.Code != tt.wantCode {
					t.Fatalf("status: want %d, got %d (body %s)", tt.wantCode, rec.Code, rec.Body.String())
				}
				hasLine(t, logs, tt.wantLog...)
				for _, part := range tt.wantNoLog {
					if strings.Contains(logs.String(), part) {
						t.Errorf("logs: want no %q in any line, got:\n%s", part, logs)
					}
				}
				if strings.Contains(logs.String(), "level=ERROR") {
					t.Errorf("logs: want no error level for a request the client sent wrong, got:\n%s", logs)
				}
			})
		}
	})

	// A backend answer the proxy relays as it came is logged at the warning level too, so an
	// operator sees the backend's error status or the model list that has no served entry to
	// build the virtual models from.
	t.Run("a backend answer relayed as it came is a warning", func(t *testing.T) {
		errorBody := `{"error":"backend exploded"}`
		proxy, logs := loggingProxy(t, jsonResponder(http.StatusBadGateway, errorBody, nil))
		if rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}}); rec.Code != http.StatusBadGateway {
			t.Fatalf("status: want %d, got %d (body %s)", http.StatusBadGateway, rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=WARN", `msg="backend returned an error, relaying it as it is"`,
			"status=502")

		proxy, logs = loggingProxy(t, jsonResponder(http.StatusBadGateway, errorBody, nil))
		if rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}, "stream": true}); rec.Code != http.StatusBadGateway {
			t.Fatalf("status: want %d, got %d (body %s)", http.StatusBadGateway, rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=WARN",
			`msg="backend returned an error for a streaming request, relaying it as it is"`,
			"status=502")

		proxy, logs = loggingProxy(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
		if rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=WARN", `msg="no reference list in backend response, relaying it as it is"`)

		proxy, logs = loggingProxy(t, jsonResponder(http.StatusOK,
			`{"data":[{"id":"another-backend-model"}]}`, nil))
		if rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil); rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=WARN",
			`msg="backend is not serving expected model, relaying its list as it is"`,
			"expected="+testServedModel)
	})

	t.Run("a streaming event rewrite", func(t *testing.T) {
		proxy, logs := loggingProxy(t, sseResponder(streamChunk(testServedModel, testServedModel)))
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}, "stream": true})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		hasLine(t, logs, "level=DEBUG", `msg="fixing model name in streaming event"`,
			"original="+testServedModel, "replacement="+testPrefix)
	})
}

// TestSensitiveHeadersRedacted covers the request headers whose value the request logger redacts: the
// API key headers and the ones the middleware redacts by default reach no log line, at INFO as at
// COMPLETE, while an ordinary header is still logged as it came.
func TestSensitiveHeadersRedacted(t *testing.T) {
	// One synthetic value per header the logger redacts.
	synthetic := map[string]string{
		"Authorization":       "Bearer synthetic-authorization-value",
		"Proxy-Authorization": "Basic synthetic-proxy-authorization-value",
		"Cookie":              "session=synthetic-cookie-value",
		"X-Api-Key":           "synthetic-x-api-key-value",
		"Api-Key":             "synthetic-api-key-value",
	}
	const ordinary = "an ordinary header value"

	for _, tt := range []struct {
		name  string
		level slog.Level
	}{
		{name: "INFO", level: slog.LevelInfo},
		{name: "COMPLETE", level: COMPLETE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			handler := newHTTPLogger(slog.New(newLogHandler(logs, tt.level))).LogFunc(
				func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("the handler could not read the request body: %v", err)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(body)
				})
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"deepseek41f","messages":[]}`))
			for header, value := range synthetic {
				req.Header.Set(header, value)
			}
			req.Header.Set("X-Ordinary", ordinary)
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}

			written := logs.String()
			for header, value := range synthetic {
				if strings.Contains(written, value) {
					t.Errorf("%s: want its value left out of the logs, got:\n%s", header, written)
				}
			}
			// The headers are logged, and only the sanitized ones are withheld: an ordinary header
			// comes through as it was sent.
			if !strings.Contains(written, ordinary) {
				t.Errorf("X-Ordinary: want an unsanitized header logged, got:\n%s", written)
			}
		})
	}
}

// TestErrorLog guards that what net/http logs goes through the logs of the proxy, at error level,
// and gets the journal priority of an error.
func TestErrorLog(t *testing.T) {
	file, stream := logFile(t)
	t.Setenv("JOURNAL_STREAM", stream)
	l := &errorLog{logger: slog.New(newLogHandler(file, slog.LevelInfo))}
	if n, err := l.Write([]byte("http: panic serving 127.0.0.1:1234\n")); err != nil || n != len("http: panic serving 127.0.0.1:1234\n") {
		t.Errorf("expected every byte taken, got %d, %v", n, err)
	}
	expected := `<3>msg="http server" error="http: panic serving 127.0.0.1:1234"` + "\n"
	if got := readLogs(t, file); got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}
