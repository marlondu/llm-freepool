// Command mockupstream is a throwaway OpenAI-compatible relay used to exercise
// the gateway without spending upstream quota (M0 spike, later: integration
// tests in M1+).
//
//	go run ./cmd/mockupstream -addr 127.0.0.1:9099
//
// It streams SSE chunks with a delay, and can be told to return 429 for a
// specific model so failover can be demonstrated:
//
//	go run ./cmd/mockupstream -fail-model mock/old:free
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9099", "listen address")
	chunks := flag.Int("chunks", 4, "number of SSE chunks to emit")
	delay := flag.Duration("delay", 150*time.Millisecond, "delay between chunks")
	failModel := flag.String("fail-model", "", "model id that always returns 429")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /key", func(w http.ResponseWriter, r *http.Request) {
		// Lets the admin "test source" action be exercised end to end without a
		// real relay (FR-1.4).
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"label":"mock-key","usage":1.5,"limit":10,"limit_remaining":8.5,"is_free_tier":true,"rate_limit":{"requests":20,"interval":"1m"}}}`))
	})
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		// A catalog shaped like OpenRouter's, so the gateway exercises its real
		// discovery + free-classification path against the mock.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
		{"id":"mock/plain:free","name":"Mock Plain (free, newest, no tools)","created":9999,"context_length":16384,
		 "pricing":{"prompt":"0","completion":"0"},"supported_parameters":[],
		 "architecture":{"input_modalities":["text"]}},
		{"id":"mock/alpha:free","name":"Mock Alpha (free)","created":2000,"context_length":131072,
		 "pricing":{"prompt":"0","completion":"0"},"supported_parameters":["tools"],
		 "architecture":{"input_modalities":["text"]}},
		{"id":"mock/beta:free","name":"Mock Beta (free)","created":1000,"context_length":32768,
		 "pricing":{"prompt":"0","completion":"0.0"},"supported_parameters":["tools","temperature"],
		 "architecture":{"input_modalities":["text","image"]}},
		{"id":"mock/gamma:free","name":"Mock Gamma (free)","created":500,"context_length":8192,
		 "pricing":{"prompt":"0","completion":"0"},"supported_parameters":["tools"],
		 "architecture":{"input_modalities":["text"]}},
		{"id":"mock/paid-newest","name":"Mock Paid (newest overall)","created":9000,"context_length":200000,
		 "pricing":{"prompt":"0.000003","completion":"0.000015"},"supported_parameters":["tools"],
		 "architecture":{"input_modalities":["text"]}}
		]}`))
	})
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		// Both tool shapes are accepted: chat completions nest the function
		// under "function", while the Responses entry point flattens it. The
		// gateway translates Responses into the chat shape, but accepting both
		// keeps this mock usable as a direct probe of either protocol.
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			Tools  []struct {
				Type     string `json:"type"`
				Name     string `json:"name"`
				Function *struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		if *failModel != "" && req.Model == *failModel {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"mock rate limited","type":"rate_limit_error"}}`))
			log.Printf("429 for %s", req.Model)
			return
		}

		// A request that offers tools answers with a function call, which is
		// what lets the SDK smoke test exercise the tool path on both entry
		// points without a real model.
		toolCalls := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			if tool.Type != "" && tool.Type != "function" {
				continue
			}
			name := tool.Name
			if tool.Function != nil && tool.Function.Name != "" {
				name = tool.Function.Name
			}
			if name == "" {
				continue
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   "call_mock_" + name,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": "{}",
				},
			})
		}

		if !req.Stream {
			log.Printf("non-stream chat for %s: tools=%d", req.Model, len(req.Tools))
			w.Header().Set("Content-Type", "application/json")
			// Content is always an explicit string, even for a tool call: the
			// chat protocol allows null there, and a null would make the
			// gateway's Responses rendering indistinguishable from an empty
			// answer.
			message := map[string]any{"role": "assistant", "content": "mock response from " + req.Model}
			finish := "stop"
			if len(toolCalls) > 0 {
				message["content"] = ""
				message["tool_calls"] = toolCalls
				finish = "tool_calls"
			}
			resp := map[string]any{
				"id":      "chatcmpl-mock",
				"object":  "chat.completion",
				"created": time.Now().Unix(),
				"model":   req.Model,
				"choices": []map[string]any{{
					"index":         0,
					"message":       message,
					"finish_reason": finish,
				}},
				"usage": map[string]int{"prompt_tokens": 3, "completion_tokens": 5, "total_tokens": 8},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		if len(toolCalls) > 0 {
			for _, call := range toolCalls {
				// The name arrives first and the arguments stream as fragments,
				// which is what the Responses converter has to reassemble.
				first := map[string]any{
					"id":      "chatcmpl-mock",
					"object":  "chat.completion.chunk",
					"created": time.Now().Unix(),
					"model":   req.Model,
					"choices": []map[string]any{{
						"index": 0,
						"delta": map[string]any{"tool_calls": []map[string]any{{
							"index": 0, "id": call["id"], "type": "function",
							"function": map[string]any{
								"name": call["function"].(map[string]any)["name"], "arguments": "",
							},
						}}},
						"finish_reason": nil,
					}},
				}
				b, _ := json.Marshal(first)
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
				time.Sleep(*delay)
			}
			final := map[string]any{
				"id":      "chatcmpl-mock",
				"object":  "chat.completion.chunk",
				"created": time.Now().Unix(),
				"model":   req.Model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
			}
			b, _ := json.Marshal(final)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			log.Printf("streamed a tool call for %s", req.Model)
			return
		}

		for i := 1; i <= *chunks; i++ {
			payload := map[string]any{
				"id":      "chatcmpl-mock",
				"object":  "chat.completion.chunk",
				"created": time.Now().Unix(),
				"model":   req.Model,
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{"content": fmt.Sprintf("chunk-%d ", i)},
					"finish_reason": nil,
				}},
			}
			b, _ := json.Marshal(payload)
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
			time.Sleep(*delay)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		log.Printf("streamed %d chunks for %s", *chunks, req.Model)
	})

	mux.HandleFunc("POST /messages/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": 42})
		log.Printf("count_tokens for %s", req.Model)
	})

	mux.HandleFunc("POST /messages", func(w http.ResponseWriter, r *http.Request) {
		// Native Anthropic Messages endpoint, so the demo can exercise both the
		// passthrough path (protocols include "anthropic") and the translation
		// path (OpenAI-only sources).
		var req struct {
			Model     string `json:"model"`
			Stream    bool   `json:"stream"`
			MaxTokens int    `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		if *failModel != "" && req.Model == *failModel {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"mock rate limited"}}`))
			log.Printf("429 (anthropic) for %s", req.Model)
			return
		}

		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"id":            "msg_mock",
				"type":          "message",
				"role":          "assistant",
				"model":         req.Model,
				"content":       []map[string]any{{"type": "text", "text": "anthropic mock reply from " + req.Model}},
				"stop_reason":   "end_turn",
				"stop_sequence": nil,
				"usage":         map[string]int{"input_tokens": 4, "output_tokens": 6},
			}
			_ = json.NewEncoder(w).Encode(resp)
			log.Printf("messages (non-stream) for %s", req.Model)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		writeEvent := func(name, payload string) {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, payload)
			flusher.Flush()
		}

		writeEvent("message_start", `{"type":"message_start","message":{"id":"msg_mock","type":"message","role":"assistant","model":"`+req.Model+`","content":[],"stop_reason":null,"usage":{"input_tokens":4,"output_tokens":0}}}`)
		writeEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		writeEvent("ping", `{"type":"ping"}`)
		for i := 1; i <= *chunks; i++ {
			writeEvent("content_block_delta", fmt.Sprintf(
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"part-%d "}}`, i))
			time.Sleep(*delay)
		}
		writeEvent("content_block_stop", `{"type":"content_block_stop","index":0}`)
		writeEvent("message_delta", fmt.Sprintf(
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":4,"output_tokens":%d}}`, *chunks))
		writeEvent("message_stop", `{"type":"message_stop"}`)
		log.Printf("streamed %d anthropic chunks for %s", *chunks, req.Model)
	})

	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("mock upstream on http://%s (fail-model=%q)", *addr, *failModel)
		if err := srv.ListenAndServe(); err != nil {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	_ = srv.Close()
}
