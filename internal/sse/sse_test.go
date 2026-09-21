package sse

import (
	"io"
	"strings"
	"testing"
)

func TestEncodeWireFormat(t *testing.T) {
	tests := []struct {
		name  string
		event Event
		want  string
	}{
		{
			name:  "data only",
			event: Event{Data: `{"a":1}`},
			want:  "data: {\"a\":1}\n\n",
		},
		{
			name:  "named event",
			event: Event{Name: "message_stop"},
			want:  "event: message_stop\ndata:\n\n",
		},
		{
			name:  "multiline data is split into data lines",
			event: Event{Name: "x", Data: "line1\nline2"},
			want:  "event: x\ndata: line1\ndata: line2\n\n",
		},
		{
			name:  "id",
			event: Event{ID: "42", Data: "d"},
			want:  "id: 42\ndata: d\n\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(Encode(tc.event)); got != tc.want {
				t.Fatalf("Encode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReaderAssemblesMultilineData(t *testing.T) {
	stream := "event: message\ndata: first\ndata: second\n\n" +
		": keep-alive comment\n" +
		"data: {\"a\":1}\n\n"
	r := NewReader(strings.NewReader(stream))

	ev, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if ev.Name != "message" || ev.Data != "first\nsecond" {
		t.Fatalf("event = %+v, want reassembled multiline data", ev)
	}

	// The comment line must be skipped, not surfaced as an event.
	ev, err = r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if ev.Data != `{"a":1}` {
		t.Fatalf("event = %+v, want the event after the comment", ev)
	}

	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("Next at end = %v, want io.EOF", err)
	}
}

func TestReaderHandlesCRLFAndNoSpace(t *testing.T) {
	stream := "data:no-space\r\ndata: second\r\n\r\n"
	r := NewReader(strings.NewReader(stream))

	ev, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if ev.Data != "no-space\nsecond" {
		t.Fatalf("Data = %q, want %q", ev.Data, "no-space\nsecond")
	}
}

// TestReaderFlushesTrailingEvent covers streams that end without a blank line,
// which some relays do on the last chunk before [DONE].
func TestReaderFlushesTrailingEvent(t *testing.T) {
	r := NewReader(strings.NewReader("data: only"))
	ev, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if ev.Data != "only" {
		t.Fatalf("Data = %q, want %q", ev.Data, "only")
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("second Next = %v, want io.EOF", err)
	}
}

func TestReaderLargePayload(t *testing.T) {
	// Tool arguments can be a single very long line; the reader must not fail
	// on it (bufio.Scanner would with the default buffer).
	big := strings.Repeat("x", 1<<20)
	r := NewReader(strings.NewReader("data: " + big + "\n\n"))

	ev, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(ev.Data) != len(big) {
		t.Fatalf("Data length = %d, want %d", len(ev.Data), len(big))
	}
}

func TestReaderRejectsUnknownField(t *testing.T) {
	r := NewReader(strings.NewReader("bogus: value\n\n"))
	if _, err := r.Next(); err == nil {
		t.Fatal("Next accepted an unknown SSE field")
	}
}

// TestRoundTrip is the contract the translators rely on.
func TestRoundTrip(t *testing.T) {
	events := []Event{
		{Name: "message_start", Data: `{"type":"message_start"}`},
		{Data: `{"type":"content_block_delta","index":0}`},
		{Name: "message_stop"},
		{Data: "multi\nline\npayload"},
	}

	var sb strings.Builder
	for _, ev := range events {
		sb.Write(Encode(ev))
	}

	r := NewReader(strings.NewReader(sb.String()))
	for i, want := range events {
		got, err := r.Next()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if got.Name != want.Name || got.Data != want.Data {
			t.Fatalf("event %d = %+v, want %+v", i, got, want)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("trailing Next = %v, want io.EOF", err)
	}
}
