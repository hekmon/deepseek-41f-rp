package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
)

// streamResponse relays a streaming backend response event by event, passing every event
// through rewrite. Note: no explicit Flush() call is needed here — the httplog middleware
// wraps the ResponseWriter and auto-flushes on every Write() when Content-Type is a
// streamable type (e.g. text/event-stream).
func streamResponse(w http.ResponseWriter, backendBody io.ReadCloser, rewrite func([]byte) []byte) error {
	buf := make([]byte, 0, 4096)
	temp := make([]byte, 4096)

	for {
		n, err := backendBody.Read(temp)
		if n > 0 {
			buf = append(buf, temp[:n]...)
		}
		if err != nil && err != io.EOF {
			return err
		}

		// Guard against unbounded buffer growth from malformed streams
		if len(buf) > maxSSEEventSize {
			return fmt.Errorf("SSE buffer exceeded maximum size (%d bytes)", maxSSEEventSize)
		}

		// Process complete SSE events (separated by double newline)
		for {
			idx := bytes.Index(buf, []byte("\n\n"))
			if idx == -1 {
				break // Need more data
			}

			event := buf[:idx+2] // Include the \n\n
			buf = buf[idx+2:]

			if _, werr := w.Write(rewrite(event)); werr != nil {
				return werr
			}
		}

		// Compact buffer to release consumed prefix memory
		if cap(buf) > 4096 && len(buf) < cap(buf)/2 {
			buf = append(make([]byte, 0, len(buf)), buf...)
		}

		if err == io.EOF {
			// Relay any trailing fragment the backend did not terminate
			if len(buf) > 0 {
				if _, werr := w.Write(rewrite(buf)); werr != nil {
					return werr
				}
			}
			return nil
		}
	}
}

// rewriteSSEEvent rewrites the payload of every SSE data line of an event that rewrite
// accepts. All other lines — event names, comments, blank separators, [DONE] and payloads
// rewrite declines — are relayed byte for byte, the line terminators included, and an
// event without a rewritten line is returned unchanged. A rewritten line is re-serialised
// as "data: " followed by the JSON text rewrite returned.
func rewriteSSEEvent(event []byte, rewrite func(payload []byte) ([]byte, bool)) []byte {
	// Trim the line terminators for processing and put the very same bytes back at the
	// end: an event the backend terminated with a blank line keeps its LF bytes, and a
	// trailing fragment the backend left unterminated stays unterminated.
	trimmed := bytes.TrimRight(event, "\n")
	terminator := event[len(trimmed):]
	var lines [][]byte
	for line := range bytes.SplitSeq(trimmed, []byte("\n")) {
		lines = append(lines, line)
	}

	modified := false
	for i, line := range lines {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		payload := bytes.TrimSpace(line[6:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		rewritten, accepted := rewrite(payload)
		if !accepted {
			continue
		}
		lines[i] = append([]byte("data: "), rewritten...)
		modified = true
	}

	if !modified {
		return event
	}

	// Reassemble the event with the terminator the backend sent
	result := bytes.Join(lines, []byte("\n"))
	result = append(result, terminator...)
	return result
}
