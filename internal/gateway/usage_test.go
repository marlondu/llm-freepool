package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestResponseUsageReadsUpstreamShapes covers every shape the gateway can relay.
//
// The point of the change is to charge what the upstream actually reported
// instead of a byte estimate, so each shape has to be recognised — and, just as
// important, has to be recognised without breaking the byte-for-byte passthrough
// the response depends on.
func TestResponseUsageReadsUpstreamShapes(t *testing.T) {
	cases := []struct {
		name  string
		head  string
		tail  string
		want  int64
		found bool
	}{
		{
			name:  "openai non-streaming, usage last",
			tail:  `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"pong"}}],"usage":{"prompt_tokens":159,"completion_tokens":8,"total_tokens":167}}`,
			want:  167,
			found: true,
		},
		{
			name:  "openai, total_tokens absent",
			tail:  `{"usage":{"prompt_tokens":100,"completion_tokens":25}}`,
			want:  125,
			found: true,
		},
		{
			name:  "anthropic non-streaming",
			tail:  `{"id":"msg_1","type":"message","content":[{"type":"text","text":"pong"}],"usage":{"input_tokens":42,"output_tokens":9}}`,
			want:  51,
			found: true,
		},
		{
			name:  "openai streaming with include_usage, final chunk",
			tail:  "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":300,\"completion_tokens\":40,\"total_tokens\":340}}\n\ndata: [DONE]\n\n",
			want:  340,
			found: true,
		},
		{
			name:  "anthropic streaming: input announced first, output last",
			head:  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":900,\"output_tokens\":1}}}\n\n",
			tail:  "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":120}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			want:  1020,
			found: true,
		},
		{
			name:  "no usage at all (streamed reply without include_usage)",
			tail:  "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: [DONE]\n\n",
			want:  0,
			found: false,
		},
		{
			name:  "error envelope carries no usage",
			tail:  `{"error":{"message":"This model is unavailable for Free.","code":402}}`,
			want:  0,
			found: false,
		},
		{
			name:  "usage object present but all zeros",
			tail:  `{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
			want:  0,
			found: false,
		},
		{
			name:  "a relay that puts usage first instead of last",
			head:  `{"usage":{"total_tokens":77},"choices":[]}`,
			tail:  `{"choices":[{"finish_reason":"stop"}]}`,
			want:  77,
			found: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := responseUsage([]byte(tc.head), []byte(tc.tail))
			if found != tc.found {
				t.Fatalf("found = %v, want %v (tokens=%d)", found, tc.found, got)
			}
			if found && got != tc.want {
				t.Fatalf("tokens = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestParseUsageSkipsTruncatedObject covers the window edge: a usage object can
// be cut in half by the tail boundary, and the previous (complete) one must be
// used rather than giving up.
func TestParseUsageSkipsTruncatedObject(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15},"tail":"aaaaaaaaaaaaaaaaaaaaaa","usage":{"prompt_tokens":99,"completion`)
	// The last object is cut; the earlier complete one must win.
	u, ok := parseUsage(body)
	if !ok {
		t.Fatal("a complete earlier usage object was not found")
	}
	if u.Total != 15 {
		t.Errorf("total = %d, want 15 from the complete object", u.Total)
	}
}

// TestUsageCaptureKeepsBothEndsAndNeverDelays is the streaming contract: the
// capture must not hold bytes back, and must keep enough of both ends.
func TestUsageCaptureKeepsBothEndsAndNeverDelays(t *testing.T) {
	var sink bytes.Buffer
	c := newUsageCapture(&sink)

	head := strings.Repeat("h", 100)
	mid := strings.Repeat("m", 50_000) // far more than the window
	tailFrag := `data: {"usage":{"total_tokens":5}}`

	for _, chunk := range []string{head, mid, tailFrag} {
		n, err := c.Write([]byte(chunk))
		if err != nil {
			t.Fatalf("write: %v", err)
		}
		if n != len(chunk) {
			t.Fatalf("wrote %d bytes, want %d: the capture must pass everything through", n, len(chunk))
		}
	}

	if sink.String() != head+mid+tailFrag {
		t.Error("the relayed body was altered")
	}
	if !bytes.HasPrefix(c.Head(), []byte(head)) {
		t.Error("head window lost the first bytes")
	}
	if len(c.Head()) > usageWindowBytes || len(c.Tail()) > usageWindowBytes {
		t.Errorf("windows grew past the limit: head=%d tail=%d", len(c.Head()), len(c.Tail()))
	}
	if !bytes.Contains(c.Tail(), []byte(`"total_tokens":5`)) {
		t.Error("tail window lost the usage fragment")
	}
}

// TestUsageCaptureMemoryIsBounded guards the point of using a window at all: a
// 50 MB completion must not be retained.
func TestUsageCaptureMemoryIsBounded(t *testing.T) {
	var sink bytes.Buffer
	c := newUsageCapture(&sink)
	chunk := bytes.Repeat([]byte("x"), 4096)
	for i := 0; i < 500; i++ { // 2 MB
		if _, err := c.Write(chunk); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if len(c.Head())+len(c.Tail()) > 2*usageWindowBytes {
		t.Errorf("retained %d bytes, want at most %d", len(c.Head())+len(c.Tail()), 2*usageWindowBytes)
	}
}

// TestUsageIsPreferredOverTheByteEstimate is the behavioural change itself.
//
// The estimate must be based on the *request plus response* bytes, because the
// prompt is not in the response body at all — and the upstream bills it anyway.
// Charging the response alone would under-count every request with a long
// prompt, which is the common case for an agent client.
func TestUsageIsPreferredOverTheByteEstimate(t *testing.T) {
	// The fixture is self-consistent on purpose: the prompt is sized at roughly
	// 8 bytes per token so the declared prompt_tokens matches the request it
	// belongs to. A fixture whose declared usage contradicts its own body would
	// make the comparison meaningless.
	const promptTokens = 150
	reqBody := []byte(`{"model":"auto","messages":[{"role":"user","content":"` +
		strings.Repeat("context ", promptTokens) + `"}],"max_tokens":48}`)
	resp := map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "pong"},
		}},
		"usage": map[string]any{
			"prompt_tokens": promptTokens, "completion_tokens": 9,
			"total_tokens": promptTokens + 9,
		},
	}
	respBody, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var sink bytes.Buffer
	c := newUsageCapture(&sink)
	if _, err := c.Write(respBody); err != nil {
		t.Fatalf("write: %v", err)
	}
	tokens, found := responseUsage(c.Head(), c.Tail())
	if !found {
		t.Fatal("usage was not found in a response that carries it")
	}
	if tokens != promptTokens+9 {
		t.Fatalf("tokens = %d, want %d", tokens, promptTokens+9)
	}

	// What the fallback would have charged, computed the way finishRequest does.
	total := len(reqBody) + len(respBody)
	estimated := int64(estimateTokens(total))
	if estimated <= tokens {
		t.Fatalf("estimate %d does not exceed the reported usage %d; the fixture is not representative", estimated, tokens)
	}
	t.Logf("byte estimate %d vs reported usage %d (%.1fx over-count)", estimated, tokens,
		float64(estimated)/float64(tokens))

	// The response-only variant is the mistake this guards: it would charge less
	// than the prompt the upstream actually billed.
	if respOnly := int64(estimateTokens(len(respBody))); respOnly > tokens {
		t.Fatalf("response-only estimate %d unexpectedly exceeds usage %d; fixture changed", respOnly, tokens)
	}
}
