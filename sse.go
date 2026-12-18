package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
)

// streamResponse relays a streaming backend response event by event, passing every event
// through rewrite. An event ends at its blank line, of LF or of CRLF. Every event is flushed as
// it is written: the request logger only flushes the content types it knows to be streams on its
// own, and the proxy relays the events of a backend that names another type, or none.
func streamResponse(w http.ResponseWriter, backendBody io.ReadCloser, rewrite func([]byte) []byte) error {
	buf := make([]byte, 0, 4096)
	temp := make([]byte, 4096)

	for {
		n, err := backendBody.Read(temp)
		if n > 0 {
			buf = append(buf, temp[:n]...)
		}

		// Guard against unbounded buffer growth from malformed streams
		if len(buf) > maxSSEEventSize {
			return fmt.Errorf("SSE buffer exceeded maximum size (%d bytes)", maxSSEEventSize)
		}

		// Process complete SSE events (separated by a blank line, LF or CRLF). The events the
		// bytes of a failed read complete are relayed before that failure ends the stream: what
		// a read returned reaches the client, as the bytes of a relayed body reach it before a
		// read failure ends the relay, and only the fragment such a read left unterminated goes
		// no further.
		for {
			end := sseEventEnd(buf)
			if end == 0 {
				break // Need more data
			}

			event := buf[:end] // Include the blank line
			buf = buf[end:]

			if _, werr := w.Write(rewrite(event)); werr != nil {
				return werr
			}
			flushResponse(w)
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
				flushResponse(w)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// sseEventEnd returns the index just past the blank line that ends the first complete event
// of buf, 0 when buf holds no complete event. A backend delimits an event's lines with LF or
// CRLF, and its blank line follows that choice: either is accepted.
func sseEventEnd(buf []byte) int {
	lf := bytes.Index(buf, []byte("\n\n"))
	crlf := bytes.Index(buf, []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return 0
	case lf < 0:
		return crlf + 4
	case crlf < 0 || lf < crlf:
		return lf + 2
	default:
		return crlf + 4
	}
}

// rewriteSSEEvent rewrites the payload of every SSE data line of an event that rewrite
// accepts. All other lines — event names, comments, blank separators, [DONE] and payloads
// rewrite declines — are relayed byte for byte, the line terminators included, and an
// event without a rewritten line is returned unchanged. A rewritten line is re-serialised
// as "data: " followed by the JSON text rewrite returned.
func rewriteSSEEvent(event []byte, rewrite func(payload []byte) ([]byte, bool)) []byte {
	// Trim the line terminators for processing and put the very same bytes back at the
	// end: an event the backend terminated with a blank line keeps its LF or CRLF bytes,
	// and a trailing fragment the backend left unterminated stays unterminated.
	trimmed := bytes.TrimRight(event, "\r\n")
	terminator := event[len(trimmed):]
	var lines [][]byte
	for line := range bytes.SplitSeq(trimmed, []byte("\n")) {
		lines = append(lines, line)
	}

	modified := false
	for i, line := range lines {
		// A line of a CRLF event ends with \r, which is not part of what the line says: the
		// rewritten line keeps it as its own ending.
		var ending []byte
		if bytes.HasSuffix(line, []byte("\r")) {
			line, ending = line[:len(line)-1], []byte("\r")
		}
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
		lines[i] = append(append([]byte("data: "), rewritten...), ending...)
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
