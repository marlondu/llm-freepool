package main

import (
	"flag"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"

	"llm-api-gateway/internal/pool"
)

// logger is a short alias so helper signatures stay readable.
type logger = *slog.Logger

// newFlagSet builds a subcommand FlagSet that does not call os.Exit on parse
// errors, so `serve` and friends stay testable.
func newFlagSet(name string, args []string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	_ = args
	return fs
}

func newLogger(format string) *slog.Logger { return newLoggerTo(os.Stdout, format) }

// newLoggerTo builds a logger writing to w. A command whose stdout is machine
// readable sends its diagnostics to stderr instead, which is the convention that
// makes `gateway accounts -tsv | ...` work without the consumer having to filter
// timestamps out of the data it is reading.
func newLoggerTo(w io.Writer, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// formatCounts renders pool composition as "available=25 candidate=3".
func formatCounts(counts map[pool.State]int) string {
	if len(counts) == 0 {
		return "(empty)"
	}
	keys := make([]string, 0, len(counts))
	for state := range counts {
		keys = append(keys, string(state))
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+itoa(counts[pool.State(k)]))
	}
	return strings.Join(parts, " ")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}
