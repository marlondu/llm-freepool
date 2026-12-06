package translate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const openAIJSONFixture = `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

const anthropicJSONFixture = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`

const openAIStreamFixture = "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n"

// TestSelectCoversEveryCombination guards the combinatorial claim: every
// (clientProto, upstreamProto, clientStream, upstreamStream) shape resolves to
// a Responder.
func TestSelectCoversEveryCombination(t *testing.T) {
	for _, client := range []string{"openai", "anthropic", "responses"} {
		for _, upstream := range []string{"openai", "anthropic"} {
			for _, cs := range []bool{false, true} {
				for _, us := range []bool{false, true} {
					if Select(client, upstream, cs, us, "m", ResponseOptions{}) == nil {
						t.Fatalf("Select(%s,%s,%v,%v) = nil", client, upstream, cs, us)
					}
				}
			}
		}
	}
}

// TestSelectPassthroughCopiesBody covers the same-protocol cases: the body is
// copied byte for byte.
func TestSelectPassthroughCopiesBody(t *testing.T) {
	for _, proto := range []string{"openai", "anthropic"} {
		var out bytes.Buffer
		n, err := Select(proto, proto, false, false, "m", ResponseOptions{})(&out, strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("%s passthrough: %v", proto, err)
		}
		if out.String() != "hello" || n != 5 {
			t.Fatalf("%s passthrough = %q, %d", proto, out.String(), n)
		}
	}
}

// TestSelectJSONToJSON covers one buffered translation per family.
func TestSelectJSONToJSON(t *testing.T) {
	cases := []struct {
		name     string
		client   string
		upstream string
		body     string
		check    func(t *testing.T, out []byte)
	}{
		{
			name: "openai upstream to responses client", client: "responses", upstream: "openai", body: openAIJSONFixture,
			check: func(t *testing.T, out []byte) {
				var obj map[string]any
				if err := json.Unmarshal(out, &obj); err != nil {
					t.Fatalf("decode: %v (%s)", err, out)
				}
				if obj["object"] != "response" {
					t.Fatalf("object = %v", obj["object"])
				}
			},
		},
		{
			name: "anthropic upstream to responses client", client: "responses", upstream: "anthropic", body: anthropicJSONFixture,
			check: func(t *testing.T, out []byte) {
				var obj map[string]any
				if err := json.Unmarshal(out, &obj); err != nil {
					t.Fatalf("decode: %v (%s)", err, out)
				}
				if obj["object"] != "response" {
					t.Fatalf("object = %v", obj["object"])
				}
			},
		},
		{
			name: "openai upstream to anthropic client", client: "anthropic", upstream: "openai", body: openAIJSONFixture,
			check: func(t *testing.T, out []byte) {
				var obj map[string]any
				if err := json.Unmarshal(out, &obj); err != nil {
					t.Fatalf("decode: %v (%s)", err, out)
				}
				if obj["type"] != "message" {
					t.Fatalf("type = %v", obj["type"])
				}
			},
		},
		{
			name: "anthropic upstream to openai client", client: "openai", upstream: "anthropic", body: anthropicJSONFixture,
			check: func(t *testing.T, out []byte) {
				var obj map[string]any
				if err := json.Unmarshal(out, &obj); err != nil {
					t.Fatalf("decode: %v (%s)", err, out)
				}
				if obj["object"] != "chat.completion" {
					t.Fatalf("object = %v", obj["object"])
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if _, err := Select(tc.client, tc.upstream, false, false, "m", ResponseOptions{})(&out, strings.NewReader(tc.body)); err != nil {
				t.Fatalf("translate: %v", err)
			}
			tc.check(t, out.Bytes())
		})
	}
}

// TestSelectStreamShapes covers the stream-producing and stream-consuming
// shapes for the Responses client against an OpenAI upstream.
func TestSelectStreamShapes(t *testing.T) {
	t.Run("stream to stream", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := Select("responses", "openai", true, true, "m", ResponseOptions{})(&out, strings.NewReader(openAIStreamFixture)); err != nil {
			t.Fatalf("translate: %v", err)
		}
		if !strings.Contains(out.String(), "response") {
			t.Fatalf("stream output = %q", out.String())
		}
	})
	t.Run("stream to json", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := Select("responses", "openai", false, true, "m", ResponseOptions{})(&out, strings.NewReader(openAIStreamFixture)); err != nil {
			t.Fatalf("translate: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(out.Bytes(), &obj); err != nil {
			t.Fatalf("decode: %v (%s)", err, out.String())
		}
		if obj["object"] != "response" {
			t.Fatalf("object = %v", obj["object"])
		}
	})
}
