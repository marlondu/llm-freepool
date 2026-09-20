// Command gateway is the llm-api-gateway server (M0 spike build).
//
// It discovers free models from a relay catalog, keeps them in a pool, and
// serves an OpenAI-compatible endpoint that routes to the newest free model.
//
// Examples:
//
//	# one-shot discovery against the real OpenRouter catalog (no key needed)
//	go run ./cmd/gateway -discover
//
//	# serve, pointing upstream at the local mock relay
//	go run ./cmd/mockupstream &
//	go run ./cmd/gateway -upstream http://127.0.0.1:9099 -discover-on-start
//
//	curl -N -H 'Content-Type: application/json' \
//	  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}' \
//	  http://127.0.0.1:8787/v1/chat/completions
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"llm-api-gateway/internal/catalog"
	"llm-api-gateway/internal/gateway"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/sched"
)

var version = "0.0.0-m0"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr            = flag.String("addr", "127.0.0.1:8787", "listen address")
		sourceBase      = flag.String("source-base", catalog.DefaultBaseURL, "catalog/API base URL (includes /api/v1)")
		upstreamBase    = flag.String("upstream", "", "upstream base URL for inference (defaults to -source-base)")
		apiKeyEnv       = flag.String("api-key-env", "OPENROUTER_API_KEY", "env var holding the upstream API key")
		models          = flag.String("models", "", "comma-separated model ids to seed the pool instead of discovering")
		stateFlag       = flag.String("state", "available", "pool state for discovered models: available|candidate")
		onlyFree        = flag.Bool("only-free", true, "restrict routing to free models")
		discover        = flag.Bool("discover", false, "fetch the catalog, print free models, and exit")
		checkKey        = flag.Bool("check-key", false, "query the relay for API key quota and exit")
		discoverOnStart = flag.Bool("discover-on-start", true, "run discovery once at startup")
		refresh         = flag.Duration("refresh", 30*time.Minute, "catalog refresh interval (0 disables)")
		topN            = flag.Int("top", 10, "how many newest free models to print with -discover")
		logFormat       = flag.String("log-format", "text", "log format: text|json")
		maxAttempts     = flag.Int("max-attempts", 2, "max upstream attempts per request")
	)
	flag.Parse()

	log := newLogger(*logFormat)
	slog.SetDefault(log)

	apiKey := os.Getenv(*apiKeyEnv)
	if *upstreamBase == "" {
		*upstreamBase = *sourceBase
	}

	client := catalog.NewClient(*sourceBase, apiKey)
	policy := catalog.FreePolicy{EnableNameRule: false}

	if *discover {
		return printDiscovery(context.Background(), client, policy, *topN)
	}
	if *checkKey {
		return printKeyInfo(context.Background(), client)
	}

	p := pool.New()
	state := parseState(*stateFlag, log)

	seed := func(ctx context.Context) error {
		if *models != "" {
			for _, id := range strings.Split(*models, ",") {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				p.Upsert(seedEntry(*sourceBase, id, state))
			}
			log.Info("pool seeded from -models", "count", p.Len())
			return nil
		}
		return discoverInto(ctx, log, client, policy, p, *sourceBase, state)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *discoverOnStart {
		if err := seed(ctx); err != nil {
			log.Warn("initial discovery failed; serving with whatever is in the pool", "err", err)
		}
	}

	scheduler := sched.New(log, 50)
	if *refresh > 0 {
		if err := scheduler.Add(sched.Job{
			Name:       "discover",
			Interval:   *refresh,
			RunOnStart: false,
			Run: func(ctx context.Context) error {
				return discoverInto(ctx, log, client, policy, p, *sourceBase, state)
			},
		}); err != nil {
			return err
		}
	}
	if err := scheduler.Start(ctx); err != nil {
		return err
	}
	defer scheduler.Stop()

	srv := &gateway.Server{
		Selector: gateway.Selector{
			Pool:     p,
			OnlyFree: *onlyFree,
		},
		Upstream:    gateway.NewUpstream(*upstreamBase, apiKey),
		Pool:        p,
		Log:         log,
		MaxAttempts: *maxAttempts,
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: SSE streams must be allowed to stay open.
	}

	counts := p.CountByState()
	log.Info("gateway listening",
		"addr", *addr,
		"version", version,
		"upstream", *upstreamBase,
		"api_key_set", apiKey != "",
		"pool_size", p.Len(),
		"pool_available", counts[pool.StateAvailable],
		"only_free", *onlyFree,
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

func newLogger(format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

func parseState(s string, log *slog.Logger) pool.State {
	switch s {
	case string(pool.StateCandidate):
		return pool.StateCandidate
	case string(pool.StateAvailable):
		return pool.StateAvailable
	default:
		log.Warn("unknown -state value; using candidate", "state", s)
		return pool.StateCandidate
	}
}

func seedEntry(sourceBase, modelID string, state pool.State) pool.Entry {
	return pool.Entry{
		ID:            "src::" + modelID,
		Source:        pool.Source{ID: "src", Name: "manual", BaseURL: sourceBase},
		ModelID:       modelID,
		DisplayName:   modelID,
		Canonical:     modelID,
		IsFree:        true,
		FreeEvidence:  "manual",
		ContextLength: 0,
		State:         state,
	}
}

// printKeyInfo reports the relay's quota view of the configured key. It costs
// no inference quota, which makes it the cheapest source health check (FR-1.4).
func printKeyInfo(ctx context.Context, client *catalog.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	info, err := client.GetKey(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("catalog      : %s\n", client.BaseURL)
	fmt.Printf("label        : %s\n", info.Label)
	fmt.Printf("free tier    : %v\n", info.IsFreeTier)
	fmt.Printf("usage        : %.4f\n", info.Usage)
	fmt.Printf("limit        : %.4f\n", info.Limit)
	fmt.Printf("limit remain : %.4f\n", info.LimitRemaining)
	if info.RateLimit.Requests > 0 {
		fmt.Printf("rate limit   : %d per %s\n", info.RateLimit.Requests, info.RateLimit.Interval)
	}
	return nil
}

// discoverInto fetches the catalog and refreshes the pool (FR-2.1, FR-2.5).
func discoverInto(ctx context.Context, log *slog.Logger, client *catalog.Client, policy catalog.FreePolicy, p *pool.Pool, sourceBase string, state pool.State) error {
	models, evidence, err := client.DiscoverFree(ctx, policy)
	if err != nil {
		return err
	}

	inserted, updated := 0, 0
	for _, m := range models {
		e := pool.Entry{
			ID:            "src::" + m.ID,
			Source:        pool.Source{ID: "src", Name: "openrouter", BaseURL: sourceBase},
			ModelID:       m.ID,
			DisplayName:   m.Name,
			Canonical:     m.Canonical(),
			IsFree:        true,
			FreeEvidence:  string(evidence[m.ID]),
			ContextLength: m.ContextLength,
			Created:       m.Created,
			Tools:         m.SupportsTools(),
			Vision:        m.SupportsVision(),
			State:         state,
		}
		if p.Upsert(e) {
			inserted++
		} else {
			updated++
		}
	}

	counts := p.CountByState()
	log.Info("discovery complete",
		"free_models", len(models),
		"inserted", inserted,
		"updated", updated,
		"pool_size", p.Len(),
		"available", counts[pool.StateAvailable],
	)
	return nil
}

// printDiscovery is the one-shot spike command: it proves outbound HTTPS,
// JSON parsing, and free classification against the live catalog.
func printDiscovery(ctx context.Context, client *catalog.Client, policy catalog.FreePolicy, topN int) error {
	start := time.Now()
	models, err := client.ListModels(ctx)
	if err != nil {
		return err
	}
	free := make([]catalog.Model, 0, len(models))
	evidence := make(map[string]catalog.Rule)
	for _, m := range models {
		if ok, rule := catalog.Classify(m, policy); ok {
			free = append(free, m)
			evidence[m.ID] = rule
		}
	}
	sort.Slice(free, func(i, j int) bool { return free[i].Created > free[j].Created })

	fmt.Printf("catalog   : %s\n", client.BaseURL)
	fmt.Printf("fetched   : %d models in %s\n", len(models), time.Since(start).Round(time.Millisecond))
	fmt.Printf("free      : %d models\n", len(free))

	counts := map[catalog.Rule]int{}
	for _, r := range evidence {
		counts[r]++
	}
	for r, n := range counts {
		fmt.Printf("  rule %-24s %d\n", r, n)
	}

	if topN > len(free) {
		topN = len(free)
	}
	fmt.Printf("\nnewest %d free models:\n", topN)
	for _, m := range free[:topN] {
		fmt.Printf("  %-52s ctx=%-8d created=%s tools=%-5v evidence=%s\n",
			m.ID, m.ContextLength, time.Unix(m.Created, 0).UTC().Format("2006-01-02"), m.SupportsTools(), evidence[m.ID])
	}
	return nil
}
