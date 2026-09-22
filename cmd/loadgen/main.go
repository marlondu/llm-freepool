// Command loadgen measures gateway latency and throughput (NFR-1).
//
// It can hit the gateway or an upstream directly, which is how the gateway's
// own overhead is separated from the upstream's latency:
//
//	go run ./cmd/mockupstream -addr 127.0.0.1:9099 -chunks 4 -delay 0 &
//	go run ./cmd/loadgen -url http://127.0.0.1:9099 -mode direct -stream=false
//	go run ./cmd/loadgen -url http://127.0.0.1:8787/v1 -key gw-... -mode gateway
//
// Reported per run: throughput, error rate, and p50/p95/p99 of total latency
// plus time-to-first-byte for streamed responses.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type result struct {
	Label       string           `json:"label"`
	Mode        string           `json:"mode"`
	Stream      bool             `json:"stream"`
	Concurrency int              `json:"concurrency"`
	Requests    int64            `json:"requests"`
	Errors      int64            `json:"errors"`
	DurationS   float64          `json:"duration_s"`
	RPS         float64          `json:"rps"`
	LatencyP50  float64          `json:"latency_p50_ms"`
	LatencyP95  float64          `json:"latency_p95_ms"`
	LatencyP99  float64          `json:"latency_p99_ms"`
	TTFTP50     float64          `json:"ttft_p50_ms,omitempty"`
	TTFTP95     float64          `json:"ttft_p95_ms,omitempty"`
	ErrorKinds  map[string]int64 `json:"error_kinds,omitempty"`
}

func main() {
	var (
		target      = flag.String("url", "http://127.0.0.1:8787/v1", "base URL to call (gateway: .../v1, direct upstream: without /v1)")
		key         = flag.String("key", os.Getenv("GATEWAY_KEY"), "API key sent as Authorization: Bearer")
		model       = flag.String("model", "auto", "model to request")
		mode        = flag.String("mode", "gateway", "gateway|direct (label + auth behaviour)")
		protocol    = flag.String("protocol", "openai", "openai|anthropic")
		concurrency = flag.Int("concurrency", 8, "parallel requests")
		duration    = flag.Duration("duration", 10*time.Second, "run duration")
		stream      = flag.Bool("stream", false, "use streamed responses")
		prompt      = flag.String("prompt", "ping", "user message content")
		jsonOut     = flag.Bool("json", false, "emit the result as JSON")
		warmup      = flag.Duration("warmup", 1*time.Second, "warmup period excluded from the report")
	)
	flag.Parse()

	if *mode == "gateway" && *protocol == "openai" {
		*target = strings.TrimSuffix(*target, "/")
	}
	res := run(runConfig{
		Target:      *target,
		Key:         *key,
		Model:       *model,
		Mode:        *mode,
		Protocol:    *protocol,
		Concurrency: *concurrency,
		Duration:    *duration,
		Stream:      *stream,
		Prompt:      *prompt,
		Warmup:      *warmup,
	})

	if *jsonOut {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
		return
	}
	printReport(res)
}

type runConfig struct {
	Target      string
	Key         string
	Model       string
	Mode        string
	Protocol    string
	Concurrency int
	Duration    time.Duration
	Stream      bool
	Prompt      string
	Warmup      time.Duration
}

// run drives the load and returns the aggregated result.
func run(cfg runConfig) result {
	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        cfg.Concurrency * 2,
			MaxIdleConnsPerHost: cfg.Concurrency * 2,
			IdleConnTimeout:     30 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		Timeout: 0, // streaming responses must not be cut off
	}

	endpoint := cfg.Target
	if cfg.Protocol == "anthropic" {
		endpoint = strings.TrimSuffix(cfg.Target, "/v1") + "/v1/messages"
	} else if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint = strings.TrimSuffix(endpoint, "/") + "/chat/completions"
	}

	var (
		mu         sync.Mutex
		latencies  []float64
		ttfts      []float64
		requests   atomic.Int64
		errors     atomic.Int64
		errorKinds = map[string]int64{}
	)

	stop := time.Now().Add(cfg.Duration)
	warmupUntil := time.Now().Add(cfg.Warmup)

	body := requestBody(cfg)
	var wg sync.WaitGroup
	for i := 0; i < cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				start := time.Now()
				ttft, err := one(cfg, client, endpoint, body, &requests)
				elapsed := time.Since(start)
				if err != nil {
					errors.Add(1)
					mu.Lock()
					errorKinds[classify(err)]++
					mu.Unlock()
					continue
				}
				if start.Before(warmupUntil) {
					continue // warmup: measure but do not report
				}
				mu.Lock()
				latencies = append(latencies, float64(elapsed.Microseconds())/1000)
				if ttft > 0 {
					ttfts = append(ttfts, float64(ttft.Microseconds())/1000)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	res := result{
		Label:       fmt.Sprintf("%s %s c=%d", cfg.Mode, protoName(cfg.Stream), cfg.Concurrency),
		Mode:        cfg.Mode,
		Stream:      cfg.Stream,
		Concurrency: cfg.Concurrency,
		Requests:    requests.Load(),
		Errors:      errors.Load(),
		DurationS:   cfg.Duration.Seconds(),
		ErrorKinds:  errorKinds,
	}
	res.RPS = float64(res.Requests) / cfg.Duration.Seconds()
	res.LatencyP50, res.LatencyP95, res.LatencyP99 = percentiles(latencies)
	if len(ttfts) > 0 {
		res.TTFTP50, res.TTFTP95, _ = percentiles(ttfts)
	}
	return res
}

func protoName(stream bool) string {
	if stream {
		return "stream"
	}
	return "json"
}

// one performs a single request, returning time-to-first-token for streams.
func one(cfg runConfig, client *http.Client, endpoint string, body []byte, requests *atomic.Int64) (time.Duration, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Key != "" {
		if cfg.Protocol == "anthropic" {
			req.Header.Set("x-api-key", cfg.Key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+cfg.Key)
		}
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	requests.Add(1)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	if !cfg.Stream {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			return 0, err
		}
		return 0, nil
	}

	// Streaming: time to the first content-carrying SSE event.
	var ttft time.Duration
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 && ttft == 0 {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") &&
				!strings.Contains(trimmed, `"role":"assistant"`) {
				ttft = time.Since(start)
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return ttft, err
		}
	}
	return ttft, nil
}

func requestBody(cfg runConfig) []byte {
	if cfg.Protocol == "anthropic" {
		payload := map[string]any{
			"model":      cfg.Model,
			"max_tokens": 64,
			"stream":     cfg.Stream,
			"messages":   []map[string]string{{"role": "user", "content": cfg.Prompt}},
		}
		data, _ := json.Marshal(payload)
		return data
	}
	payload := map[string]any{
		"model":    cfg.Model,
		"stream":   cfg.Stream,
		"messages": []map[string]string{{"role": "user", "content": cfg.Prompt}},
	}
	data, _ := json.Marshal(payload)
	return data
}

func classify(err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "status 429"):
		return "429 rate limited"
	case strings.HasPrefix(msg, "status 5"):
		return "5xx"
	case strings.HasPrefix(msg, "status 4"):
		return "other 4xx"
	default:
		return "transport"
	}
}

func percentiles(values []float64) (p50, p95, p99 float64) {
	if len(values) == 0 {
		return 0, 0, 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	sort.Float64s(sorted)
	at := func(p float64) float64 {
		idx := int(math.Round(p * float64(len(sorted)-1)))
		return sorted[idx]
	}
	return at(0.50), at(0.95), at(0.99)
}

func printReport(r result) {
	fmt.Printf("%-22s %8.1f req/s  %6.0f req  %5d err  p50 %7.1f ms  p95 %7.1f ms  p99 %7.1f ms",
		r.Label, r.RPS, float64(r.Requests), r.Errors, r.LatencyP50, r.LatencyP95, r.LatencyP99)
	if r.TTFTP50 > 0 {
		fmt.Printf("  ttft p50 %6.1f ms  p95 %6.1f ms", r.TTFTP50, r.TTFTP95)
	}
	fmt.Println()
	for kind, n := range r.ErrorKinds {
		fmt.Printf("%-22s   error %s x%d\n", "", kind, n)
	}
}
