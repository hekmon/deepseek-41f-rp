package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
	if err := os.Unsetenv("JOURNAL_STREAM"); err != nil {
		t.Fatal(err)
	}
	slog.New(newLogHandler(hand, slog.LevelInfo)).Warn("warning")
	if got := readLogs(t, hand); !strings.HasPrefix(got, "time=") || !strings.Contains(got, " level=WARN msg=warning\n") {
		t.Errorf("expected a text line with its time and level without JOURNAL_STREAM, got %q", got)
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
