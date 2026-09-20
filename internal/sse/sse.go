// Package sse implements the Server-Sent Events framing used by both the
// OpenAI and Anthropic streaming protocols (FR-6.7).
package sse

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

// Event is one Server-Sent Event.
type Event struct {
	Name string // "event:" field; empty means the default "message" type
	Data string // assembled "data:" lines, joined with "\n"
	ID   string
}

// Encode renders an event in wire format, terminated by a blank line.
func Encode(e Event) []byte {
	var b bytes.Buffer
	if e.Name != "" {
		b.WriteString("event: ")
		b.WriteString(e.Name)
		b.WriteByte('\n')
	}
	if e.ID != "" {
		b.WriteString("id: ")
		b.WriteString(e.ID)
		b.WriteByte('\n')
	}
	if e.Data == "" {
		b.WriteString("data:\n")
	} else {
		for _, line := range strings.Split(e.Data, "\n") {
			b.WriteString("data: ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteByte('\n')
	return b.Bytes()
}

// Reader decodes an SSE stream.
type Reader struct {
	sc *bufio.Scanner
}

// NewReader wraps r in an SSE reader with a generous line limit, since some
// providers emit single-line payloads containing very large tool arguments.
func NewReader(r io.Reader) *Reader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return &Reader{sc: sc}
}

// Next returns the next event, or io.EOF at end of stream.
//
// Comment lines (":", used as heartbeats) are skipped.
func (r *Reader) Next() (Event, error) {
	var ev Event
	var data []string
	sawField := false

	for {
		if !r.sc.Scan() {
			if err := r.sc.Err(); err != nil {
				return Event{}, err
			}
			if sawField {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			return Event{}, io.EOF
		}
		line := strings.TrimSuffix(r.sc.Text(), "\r")

		if line == "" { // dispatch
			if !sawField {
				continue
			}
			ev.Data = strings.Join(data, "\n")
			return ev, nil
		}
		if strings.HasPrefix(line, ":") { // comment / heartbeat
			continue
		}

		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")

		sawField = true
		switch field {
		case "event":
			ev.Name = value
		case "data":
			data = append(data, value)
		case "id":
			ev.ID = value
		case "retry":
			// Not needed by this gateway; ignored on purpose.
		default:
			return Event{}, fmt.Errorf("sse: unknown field %q", field)
		}
	}
}
