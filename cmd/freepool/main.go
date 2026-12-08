// Command freepool is the llm-freepool server and CLI.
//
// Subcommands:
//
//	freepool                 serve the compatible API (default)
//	freepool discover        fetch catalogs, refresh the free-model pool
//	freepool probe           verify pooled models and update their state
//	freepool pool            list the model pool
//	freepool events          read the management audit stream
//	freepool requests        search the persisted request trace
//	freepool tasks          task run history (what failed while you were away)
//	freepool check-key       report upstream quota for each source
//	freepool init            write a sample config.json
//
// Examples:
//
//	freepool init -config config.json
//	freepool discover -config config.json
//	freepool probe -config config.json -max 5
//	freepool pool -config config.json -state available
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"llm-freepool/internal/account"
	"llm-freepool/internal/admin"
	"llm-freepool/internal/auth"
	"llm-freepool/internal/buildinfo"
	"llm-freepool/internal/catalog"
	"llm-freepool/internal/config"
	"llm-freepool/internal/credential"
	"llm-freepool/internal/eventlog"
	"llm-freepool/internal/gateway"
	"llm-freepool/internal/journal"
	"llm-freepool/internal/metrics"
	"llm-freepool/internal/policy"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/probe"
	"llm-freepool/internal/router"
	"llm-freepool/internal/routes"
	"llm-freepool/internal/sched"
	"llm-freepool/internal/secretstore"
	"llm-freepool/internal/state"
	"llm-freepool/internal/upstream"
	"llm-freepool/internal/web"
)

const usage = `llm-freepool — free-model pool with an OpenAI-compatible front door

usage: freepool [command] [flags]

commands:
  serve        run the HTTP gateway (default)
  discover     fetch catalogs and refresh the pool
  probe        probe pooled models and update their state
  pool         list the model pool
  events       read the management audit stream (who changed what, when)
  requests     search the request trace (which request, which model, what status)
  tasks        task run history, including failures from before a restart
  check-config validate the configuration and environment, then exit
  check-key    report upstream quota per source
  keys         manage client API keys (list|create|update|revoke|delete)
  setkey       manage upstream credentials in the encrypted store (set|list|delete)
  accounts     show the account directory (read-only; -tsv for scripts)
  init         write a sample config.json
  version      print the build identity (release, commit, go version)

run "freepool <command> -h" for the flags of a command.`

// accountsLoadError explains a fatal account-directory load failure.
//
// The wording matters more here than for most startup errors: the operator is being
// told to go edit a file by hand, and the file holds password hashes. What they must
// not do is delete it to "get unstuck" — that discards every account, and with T7 in
// place the gateway would then mint a *new* administrator, which is a privilege
// change disguised as a fix.
func accountsLoadError(err error, stateDir string) error {
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if info, statErr := os.Stat(stateDir); statErr == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			owner = fmt.Sprintf("%d:%d", st.Uid, st.Gid)
		}
	}
	return fmt.Errorf("load accounts: %w\n"+
		"  refusing to start: the user directory is unreadable, and who holds the admin role must be known\n"+
		"  do NOT delete users.json to get past this — that discards every account, and the gateway will\n"+
		"  then create a new administrator, which is a privilege change rather than a fix\n"+
		"  check the file (owner must be the service user, mode 0600), or restore it from backups/:\n"+
		"    chown %s %s/users.json\n"+
		"  then: systemctl restart %s",
		err, owner, stateDir, serviceUnitName)
}

// countAdmins reports how many active administrators exist, for the startup line.
func countAdmins(s *account.Store) int {
	n := 0
	for _, u := range s.List() {
		if u.Role == account.RoleAdmin && u.Status == account.StatusActive {
			n++
		}
	}
	return n
}

// keysLoadError explains a fatal client-key load failure.
//
// Unlike the pool state, an unreadable keys file is deliberately fatal here, and
// the asymmetry is worth stating: the pool can be rebuilt by discovery and
// probing, whereas the key file is the credential store. Falling back to a
// backup would silently run with a rolled-back key set, so a key revoked after
// that backup was taken could authenticate again. Refusing to start is the safe
// choice.
//
// The trade-off is availability: a permissions problem (for example a CLI run as
// root leaving a root-owned keys.json) crash-loops the unit until an operator
// fixes it. So the message must say what happened and what to do, rather than
// the bare "recovered from ..." that store.Load produces — which reads like
// success right before the process exits non-zero.
func keysLoadError(err error, stateDir string) error {
	// Name the owner the file should have — the state directory's — because
	// that is the account the service runs as, not whoever ran the command that
	// broke it.
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if info, statErr := os.Stat(stateDir); statErr == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			owner = fmt.Sprintf("%d:%d", st.Uid, st.Gid)
		}
	}
	return fmt.Errorf("load api keys: %w\n"+
		"  refusing to start: the key file is unreadable and starting anyway would run with a "+
		"rolled-back key set, so a revoked key could authenticate again\n"+
		"  fix the file (owner must be the service user, mode 0600) or delete it to start with no client keys:\n"+
		"    chown %s %s/keys.json\n"+
		"  then: systemctl restart %s",
		err, owner, stateDir, serviceUnitName)
}

// serviceUnitName is the systemd unit the install script manages. It appears in
// operator-facing error text; the process does not talk to systemd itself.
const serviceUnitName = "llm-freepool"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	command := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command = args[0]
		args = args[1:]
	}

	switch command {
	case "serve":
		return cmdServe(args)
	case "discover":
		return cmdDiscover(args)
	case "probe":
		return cmdProbe(args)
	case "pool":
		return cmdPool(args)
	case "events":
		return cmdEvents(args)
	case "requests":
		return cmdRequests(args)
	case "tasks":
		return cmdTasks(args)
	case "check-key":
		return cmdCheckKey(args)
	case "check-config":
		return cmdCheckConfig(args)
	case "keys":
		return cmdKeys(args)
	case "setkey":
		return cmdSetkey(args)
	case "accounts":
		return cmdAccounts(args)
	case "init":
		return cmdInit(args)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "version":
		fmt.Println(buildinfo.Describe())
		return nil
	default:
		fmt.Println(usage)
		return fmt.Errorf("unknown command %q", command)
	}
}

// --- shared flags ---

type commonFlags struct {
	configPath string
	logFormat  string
	stateDir   string
	// Synthetic single-source mode, used by scripts and tests when there is no
	// config file yet.
	sourceBase string
	apiKeyEnv  string
	sourceID   string
}

func addCommon(fs *flag.FlagSet, cf *commonFlags, withSynthetic bool) {
	fs.StringVar(&cf.configPath, "config", "", "path to config.json (defaults to ./config.json when present)")
	fs.StringVar(&cf.logFormat, "log-format", "text", "log format: text|json")
	fs.StringVar(&cf.stateDir, "state-dir", "", "override the state directory")
	if withSynthetic {
		fs.StringVar(&cf.sourceBase, "source-base", "", "override the first source's base URL (synthetic mode)")
		fs.StringVar(&cf.apiKeyEnv, "api-key-env", "OPENROUTER_API_KEY", "env var holding the API key (synthetic mode)")
		fs.StringVar(&cf.sourceID, "source-id", "src", "source id used in synthetic mode")
	}
}

// loadConfig resolves the configuration: an explicit -config, or ./config.json,
// or a synthetic single-source config built from flags.
// configFile resolves which file the configuration comes from. An empty result
// means synthetic mode (no file), in which case admin edits are not persisted.
func configFile(cf commonFlags) string {
	if cf.configPath != "" {
		return cf.configPath
	}
	if _, err := os.Stat("config.json"); err == nil {
		return "config.json"
	}
	return ""
}

func loadConfig(cf commonFlags, log logger) (config.Config, error) {
	path := configFile(cf)

	var cfg config.Config
	if path != "" {
		loaded, err := config.Load(path)
		if err != nil {
			return config.Config{}, err
		}
		cfg = loaded
		log.Info("config loaded", "path", path, "sources", len(cfg.Sources))
	} else {
		base := cf.sourceBase
		if base == "" {
			base = catalog.DefaultBaseURL
		}
		cfg = config.Default()
		cfg.Sources = []config.Source{{
			ID:        cf.sourceID,
			Name:      "synthetic",
			Type:      config.TypeOpenRouter,
			BaseURL:   base,
			APIKeyEnv: cf.apiKeyEnv,
		}}
		log.Info("no config file; using synthetic single-source config", "base_url", base)
	}

	cfg.ApplyEnvOverrides()
	if cf.stateDir != "" {
		cfg.StateDir = cf.stateDir
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// buildRegistry turns configured sources into an upstream registry, resolving
// credentials from the encrypted secret store (FR-10.2, D23).
func buildRegistry(cfg config.Config, secrets *secretstore.Store, log logger) (*upstream.Registry, []string) {
	reg := upstream.NewRegistry()
	var missing []string

	for _, s := range cfg.Sources {
		keys := make([]*upstream.Key, 0, 1)
		if name := s.KeyName(); name != "" {
			value := ""
			if secrets != nil {
				value = secrets.Get(name)
			}
			if value != "" {
				keys = append(keys, upstream.NewKey(s.ID+"-key1", value))
			} else {
				missing = append(missing, fmt.Sprintf("%s (%s)", s.ID, name))
			}
		}

		src := upstream.NewSource(s.ID, s.Name, s.BaseURL, keys, s.RPM)
		src.Type = s.Type
		src.SetProtocols(s.EffectiveProtocols())
		src.CountTokens = s.CountTokens
		for name, value := range s.ExtraHeaders {
			if src.Headers == nil {
				src.Headers = map[string][]string{}
			}
			src.Headers.Set(name, value)
		}
		src.Disabled = !s.IsEnabled()
		reg.Add(src)

		log.Info("source registered",
			"id", s.ID, "type", s.Type, "base_url", s.BaseURL,
			"protocols", strings.Join(s.EffectiveProtocols(), "+"),
			"keys", len(keys), "enabled", s.IsEnabled(), "rpm_limit", s.RPM)
	}
	return reg, missing
}

// --- state persistence ---

// stateStore bundles the persistence seams the gateway uses. It is an
// interface set, not a path table: restore and persist depend on the narrow
// interfaces they actually need (FR-13.1), so a different backend can be
// substituted without touching this file.
type stateStore struct {
	Pool   state.PoolStore
	Budget state.BudgetStore
	Config state.ConfigStore
	// paths only feed log lines and the CLI's "a server is running" warning;
	// persistence itself goes through the interfaces above.
	paths *state.Files
}

// newStateStore wires the file-backed implementation. configPath is passed
// through verbatim because the configuration may legitimately live outside the
// state directory (deploy installs it into the state dir, but -config may point
// anywhere); the CLI commands never save the config, so they pass "".
func newStateStore(dir, configPath string) stateStore {
	files := state.NewFiles(dir).WithConfigPath(configPath)
	return stateStore{Pool: files, Budget: files, Config: files, paths: files}
}

// restoreState loads the pool and the probe budget at startup.
//
// Both failures are warnings, never fatal: a missing file is a normal first run,
// and a damaged one must not stop the gateway from serving (NFR-2, FR-12.6 —
// never silently reset the pool).
func restoreState(st stateStore, p *pool.Pool, budget *probe.Budget, log logger) error {
	poolData, err := st.Pool.LoadPool()
	switch {
	case state.IsNotFound(err):
		log.Info("no pool state yet; starting empty", "path", st.paths.Path(state.FilePool))
	case err != nil:
		log.Warn("pool state problem", "path", st.paths.Path(state.FilePool), "err", err)
		fallthrough
	default:
		if len(poolData.Entries) > 0 {
			p.Restore(poolData.Entries)
			log.Info("pool restored", "entries", len(poolData.Entries), "path", st.paths.Path(state.FilePool))
		}
	}

	budgetData, err := st.Budget.LoadBudget()
	switch {
	case state.IsNotFound(err):
	case err != nil:
		log.Warn("probe budget problem", "path", st.paths.Path(state.FileBudget), "err", err)
	default:
		budget.Restore(budgetData)
	}

	return nil
}

// persistedRevs is what the last successful write covered. Both counters are
// needed: Revision answers "did anything change at all", MetaRevision answers
// "did anything outside the request-statistics path change".
type persistedRevs struct {
	all  uint64
	meta uint64
}

// persistState writes pool and budget state, skipping unchanged pools.
//
// The revision check is the reason this is cheap on a quiet gateway: most ticks
// write nothing at all (see docs/requirements-20260928.md §2.1).
//
// When something did change, it writes as little as it can (FR-13.2). The split
// is driven by MetaRevision rather than by guessing from the data:
//
//   - only request statistics moved -> write the hot plane alone, which is a few
//     kilobytes instead of the whole pool;
//   - anything else moved (discovery, probing, a state transition, an operator
//     action) -> write both, because the cold plane is what decides routing.
//
// force is the shutdown path and always writes everything, so a clean stop
// leaves a fully compacted state directory.
//
// The error is returned as well as logged. Logging alone is what made the persist
// job unable to report a failure: it logged and returned normally, so a state
// write that failed was invisible to the run history (FR-7.6) — and a failed state
// write is precisely the class of failure an operator most needs to find after a
// weekend away. The scheduled caller propagates it; the one-shot callers log and
// carry on, because failing a command that already did its work helps nobody.
func persistState(st stateStore, p *pool.Pool, budget *probe.Budget, last *persistedRevs, log logger, force bool) (uint64, error) {
	rev, meta := p.Revision(), p.MetaRevision()
	if !force && rev == last.all {
		return rev, nil
	}

	coldStale := force || meta != last.meta
	snapshot := p.Snapshot()

	var err error
	if coldStale {
		err = st.Pool.SavePool(snapshot)
	} else {
		err = st.Pool.SavePoolStats(snapshot)
	}
	if err != nil {
		log.Error("failed to persist pool", "err", err)
		// The revision is deliberately not advanced, so the next tick retries
		// instead of treating an unwritten state as saved.
		return rev, err
	}
	// The budget is a handful of counters (167 bytes measured), so it is written
	// whenever anything at all changed rather than tracked separately.
	var budgetErr error
	if err := st.Budget.SaveBudget(budget.Snapshot()); err != nil {
		log.Error("failed to persist probe budget", "err", err)
		budgetErr = err
	}
	last.all, last.meta = rev, meta
	return rev, budgetErr
}

// persistKeys saves the client keys when they changed.
//
// It returns the error for the same reason persistState does: a key file that
// failed to persist means a key revoked here still authenticates after a restart,
// and that has to be visible in the run history rather than only in the log.
func persistKeys(store *auth.Store) error {
	if store.Len() == 0 {
		return nil
	}
	if err := store.Save(); err != nil {
		slog.Default().Error("failed to persist api keys", "err", err)
		return err
	}
	return nil
}

// redactLabel strips anything credential-shaped out of a relay's self-reported
// label.
//
// Why: the label is untrusted input from a third party, and it reaches both the
// CLI output and the admin API response body. OpenRouter happens to return its
// /key "label" already truncated (key[:12] + "..." + key[-3:]), but a relay is
// free to echo the key verbatim, and FR-10.2 requires that a secret never
// appears in a response. So anything that looks like a key is masked here
// rather than relying on the relay's discretion.
//
// A readable human label ("prod laptop", "ci-runner") is left alone: the point
// is to make the report useful, not to redact everything.
func redactLabel(label string) string {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" {
		return ""
	}
	// A label with spaces is a human name, not a token.
	if strings.ContainsAny(trimmed, " \t") {
		return trimmed
	}
	// Already elided by the relay: nothing left to hide.
	if strings.Contains(trimmed, "...") || strings.Contains(trimmed, "…") {
		return trimmed
	}
	if looksLikeCredential(trimmed) {
		return upstream.Mask(trimmed)
	}
	return trimmed
}

// credentialPrefixes are the token formats seen across relay providers.
var credentialPrefixes = []string{
	"sk-", "sk-or-", "sk-or1", "ms-", "gw-", "gsk_", "xai-", "AIza", "hf_", "csk-",
}

// looksLikeCredential reports whether a whitespace-free token is probably a
// secret. Known provider prefixes are decisive; otherwise a long unbroken token
// with no separators is treated as a secret, because no human label looks like
// that and being wrong in this direction only costs readability.
func looksLikeCredential(s string) bool {
	for _, p := range credentialPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return len(s) >= 24 && !strings.ContainsAny(s, "-_./:")
}

// --- discovery ---

// catalogOptions builds adapter options for a source.
func catalogOptions(s config.Source, secrets *secretstore.Store, httpClient *http.Client) catalog.Options {
	if httpClient == nil {
		httpClient = upstream.NewHTTPClient()
	}
	return catalog.Options{
		BaseURL:           s.BaseURL,
		APIKey:            sourceKey(s, secrets),
		HTTP:              httpClient,
		ExcludeIDPatterns: s.FreeRules.ExcludeIDPatterns,
	}
}

// sourceCheckResult carries whichever self-check detail the relay supports.
type sourceCheckResult struct {
	check  catalog.SourceCheck
	key    catalog.KeyInfo
	hasKey bool
}

// sourceSelfCheck asks a relay whether it is usable (FR-1.4).
//
// It prefers the quota endpoint (OpenRouter GET /key), which proves the
// credential and reports the remaining allowance for free, and falls back to a
// catalog self-check for relays that have none (ModelScope). Neither path
// spends inference quota (FR-3.2).
func sourceSelfCheck(ctx context.Context, provider catalog.Provider) (sourceCheckResult, error) {
	var res sourceCheckResult
	if ki, ok := provider.(catalog.KeyInspector); ok {
		if info, err := ki.GetKey(ctx); err == nil {
			info.Label = redactLabel(info.Label)
			res.key = info
			res.hasKey = true
			return res, nil
		}
		// Fall through: a relay may lack /key yet still serve a catalog.
	}
	sc, ok := provider.(catalog.SelfChecker)
	if !ok {
		return res, errors.New("relay exposes no self-check endpoint")
	}
	check, err := sc.SelfCheck(ctx)
	if err != nil {
		return res, err
	}
	res.check = check
	return res, nil
}

// discoverSource refreshes the pool from one source's catalog (FR-2.1/FR-2.5).
//
// It also prunes: an entry this source no longer qualifies (the model vanished,
// turned paid, or fell below the size gate) is removed, unless the operator
// locked, pinned or added it by hand. Discovery is the only writer that knows
// the whole catalog, so this is the only place the reconciliation can happen.
func discoverSource(ctx context.Context, log logger, cfg config.Config, s config.Source, secrets *secretstore.Store, p *pool.Pool, state pool.State) (inserted, updated, free, pruned int, err error) {
	provider := catalog.ProviderFor(catalog.KindForType(s.Type), catalogOptions(s, secrets, nil))
	policy := catalog.FreePolicy{
		Allowlist:          s.FreeRules.Allowlist,
		Denylist:           s.FreeRules.Denylist,
		EnableNameRule:     s.FreeRules.EnableNameRule,
		DenyNonZeroRequest: s.FreeRules.DenyPaidRequest,
		AssumeAllFree:      s.FreeRules.AssumeAllFree,
		MinParamsB:         s.FreeRules.MinParamsB,
		UnknownParamsKeep:  s.FreeRules.UnknownParamsKeep,
		AnonymousPatterns:  s.FreeRules.AnonymousIDPatterns,
	}

	models, err := provider.ListModels(ctx)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("source %s: %w", s.ID, err)
	}
	freeModels, evidence := catalog.FilterFree(models, policy)
	qualify := make(map[string]bool, len(freeModels))
	for _, m := range freeModels {
		est := catalog.EstimateParams(m)
		e := pool.Entry{
			ID:            pool.EntryID(s.ID, m.ID),
			Source:        pool.Source{ID: s.ID, Name: s.Name, BaseURL: s.BaseURL, Disabled: !s.IsEnabled()},
			ModelID:       m.ID,
			DisplayName:   m.Name,
			Canonical:     m.Canonical(),
			IsFree:        true,
			FreeEvidence:  string(evidence[m.ID]),
			ContextLength: m.ContextLength,
			Created:       m.Created,
			Tools:         m.SupportsTools(),
			Vision:        m.SupportsVision(),
			JSON:          m.SupportsJSON(),
			State:         state,
		}
		if est.Known {
			e.EstimatedParamsB = est.Billions
			e.SizeEvidence = fmt.Sprintf("%s:%.4gB", est.Source, est.Billions)
		}
		qualify[e.ID] = true
		if p.Upsert(e) {
			inserted++
		} else {
			updated++
		}
	}

	if s.FreeRules.PruneMissingEnabled() {
		pruned = pruneUnqualified(p, s.ID, qualify)
	}
	return inserted, updated, len(freeModels), pruned, nil
}

// pruneUnqualified removes this source's discovery-managed entries that the
// latest catalog run no longer qualifies (model gone, turned paid, or below the
// size threshold). Operator intent wins: locked, pinned and hand-added entries
// are never removed.
func pruneUnqualified(p *pool.Pool, sourceID string, qualify map[string]bool) int {
	removed := 0
	for _, e := range p.All() {
		if e.Source.ID != sourceID || qualify[e.ID] {
			continue
		}
		// Hand-added entries carry no discovery rule (the console and the
		// -models seed both write "manual").
		if e.Manual.Locked || e.Manual.Pinned || e.FreeEvidence == "" || e.FreeEvidence == "manual" {
			continue
		}
		if p.Delete(e.ID) {
			removed++
		}
	}
	return removed
}

// openSecrets opens the encrypted credential store, seeding it from the
// pre-D23 environment variables on first run (D23).
//
// A store that cannot be opened is logged and nil is returned: the gateway
// then starts with no upstream credentials, which is visible (every request
// fails) rather than silently using stale keys.
func openSecrets(cfg config.Config, log logger) *secretstore.Store {
	store, err := secretstore.Open(cfg.StateDir)
	if err != nil {
		log.Error("could not open the credential store; upstream calls will be unauthenticated",
			"err", err, "hint", "check "+cfg.StateDir+" is owned by the service user")
		return nil
	}
	seedLegacyEnv(cfg, store, log)
	return store
}

// seedLegacyEnv copies credentials from the environment into the store once,
// for configs written before D23. The variable name becomes the store name, so
// an existing config keeps working without an edit.
func seedLegacyEnv(cfg config.Config, store *secretstore.Store, log logger) {
	for _, src := range cfg.Sources {
		name := src.KeyName()
		if name == "" || store.Get(name) != "" {
			continue
		}
		v := os.Getenv(name)
		if v == "" {
			continue
		}
		if err := store.Set(name, v); err != nil {
			log.Error("could not seed the credential store from the environment", "source", src.ID, "err", err)
			continue
		}
		log.Info("seeded the credential store from environment variables",
			"source", src.ID, "credential", name,
			"hint", "the environment is no longer read; manage keys in the console")
	}
}

// sourceKey returns the configured credential for a source.
func sourceKey(s config.Source, secrets *secretstore.Store) string {
	return credential.New(secrets).Value(s)
}

func cmdDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	jsonOut := fs.Bool("json", false, "emit the result as JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	warnIfStateBusy(cfg.StateDir, log, "discover")
	paths := newStateStore(cfg.StateDir, "")

	p := pool.NewWithPolicy(pool.DefaultPolicy())
	budget := probe.NewBudget()
	if err := restoreState(paths, p, budget, log); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	state := discoveredState(cfg)
	type result struct {
		Source   string `json:"source"`
		Free     int    `json:"free"`
		Inserted int    `json:"inserted"`
		Updated  int    `json:"updated"`
		Pruned   int    `json:"pruned"`
		Error    string `json:"error,omitempty"`
	}
	results := make([]result, 0, len(cfg.Sources))

	// One store open per discovery run: decrypting secrets.json once, not
	// once per source.
	secrets := openSecrets(cfg, log)

	for _, s := range cfg.Sources {
		if !s.IsEnabled() {
			log.Info("source disabled; skipping", "source", s.ID)
			continue
		}
		inserted, updated, free, pruned, err := discoverSource(ctx, log, cfg, s, secrets, p, state)
		r := result{Source: s.ID, Free: free, Inserted: inserted, Updated: updated, Pruned: pruned}
		if err != nil {
			r.Error = err.Error()
			log.Warn("discovery failed", "source", s.ID, "err", err)
		} else {
			log.Info("discovery complete", "source", s.ID, "free_models", free, "inserted", inserted, "updated", updated, "pruned", pruned)
		}
		results = append(results, r)
	}

	counts := p.CountByState()
	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{
			"sources": results, "pool_size": p.Len(), "by_state": counts,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	fmt.Printf("pool: %d entries\n", p.Len())
	for _, r := range results {
		if r.Error != "" {
			fmt.Printf("  %-16s ERROR %s\n", r.Source, r.Error)
			continue
		}
		fmt.Printf("  %-16s free=%-4d new=%-4d updated=%-4d pruned=%-4d\n", r.Source, r.Free, r.Inserted, r.Updated, r.Pruned)
	}
	fmt.Printf("states: %s\n", formatCounts(counts))
	return nil
}

// sourceL2Limit builds the per-source probe budget resolver for a config
// snapshot. It is rebuilt on every config change, so a source added or edited at
// runtime gets its override without a restart.
func sourceL2Limit(cfg config.Config) func(string) int {
	global := cfg.Probe.Limit()
	limits := make(map[string]int, len(cfg.Sources))
	for _, s := range cfg.Sources {
		limits[s.ID] = s.EffectiveL2Limit(global)
	}
	return func(sourceID string) int {
		if v, ok := limits[sourceID]; ok {
			return v
		}
		return global
	}
}

// discoveredState decides what state freshly discovered models get. When
// probing is on, they are candidates until a probe passes (FR-5.1 rule 5).
func discoveredState(cfg config.Config) pool.State {
	if cfg.Probe.IsEnabled() && cfg.Policy.ProbeRequired() {
		return pool.StateCandidate
	}
	return pool.StateAvailable
}

// routingConfig maps the policy section onto the router and breaker values.
// The projection lives in internal/policy so the console shows the same
// effective values routing uses (AGENTS.md rule 6).
func routingConfig(cfg config.Config) (router.Weights, pool.BreakerPolicy) {
	proj := policy.Project(cfg.Policy)
	return proj.Weights, proj.Breaker
}

// buildPolicies projects the configuration onto the router's named policy list.
//
// The default policy is first and always present, which is what makes "auto"
// stable: it exists even in a config written before named policies did. Named
// policies follow in file order, and that order is what /v1/models advertises.
func buildPolicies(cfg config.Config) []router.Policy {
	out := make([]router.Policy, 0, 1+len(cfg.Policies))
	out = append(out, policy.ProjectPolicy(cfg.Policy, router.DefaultPolicyName, router.DefaultPolicyDescription))
	for _, np := range cfg.Policies {
		out = append(out, policy.ProjectPolicy(np.Policy, np.Name, np.Description))
	}
	return out
}

// --- probing ---

func cmdProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	force := fs.Bool("force", false, "probe even entries that are not due yet")
	max := fs.Int("max", 0, "maximum number of entries to probe (0 = no cap)")
	sourceID := fs.String("source", "", "limit probing to one source id")
	jsonOut := fs.Bool("json", false, "emit the report as JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	warnIfStateBusy(cfg.StateDir, log, "probe")
	paths := newStateStore(cfg.StateDir, "")

	p := pool.NewWithPolicy(pool.DefaultPolicy())
	budget := probe.NewBudget()
	if err := restoreState(paths, p, budget, log); err != nil {
		return err
	}

	reg, missing := buildRegistry(cfg, openSecrets(cfg, log), log)
	for _, m := range missing {
		log.Warn("no credentials for source; probes will be unauthenticated", "source", m)
	}

	pr := &probe.Prober{
		Pool:         p,
		Registry:     reg,
		Budget:       budget,
		Log:          log,
		HTTPClient:   upstream.NewHTTPClient(),
		Concurrency:  cfg.Probe.Concurrency,
		Timeout:      cfg.ProbeTimeout(),
		DailyL2Limit: cfg.Probe.Limit(),
		TrustL1:      cfg.Probe.TrustL1Enabled(),
		Levels:       cfg.Probe.Levels,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	report := pr.Run(ctx, probe.Options{Force: *force, Max: *max, SourceID: *sourceID})

	// The error is already logged inside; this one-shot caller has done its work.
	_, _ = persistState(paths, p, budget, &persistedRevs{}, log, true)

	if *jsonOut {
		data, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	fmt.Printf("probed %d of %d considered in %dms (budget-skipped %d, source-skipped %d)\n",
		report.Probed, report.Considered, report.DurationMS, report.SkippedBudget, report.SkippedSource)
	if len(report.ByVerdict) > 0 {
		fmt.Println("verdicts:")
		for verdict, n := range report.ByVerdict {
			fmt.Printf("  %-16s %d\n", verdict, n)
		}
	}
	if len(report.Results) > 0 {
		fmt.Println("results:")
		for _, r := range report.Results {
			detail := r.Evidence
			if detail == "" {
				detail = r.Error
			}
			fmt.Printf("  %-8s %-46s %-14s %s\n", r.Level, truncate(r.ModelID, 46), r.Verdict, truncate(detail, 60))
		}
	}
	for source, reason := range report.StoppedSource {
		fmt.Printf("stopped source %s: %s\n", source, reason)
	}
	fmt.Printf("states: %s\n", formatCounts(p.CountByState()))
	return nil
}

// --- pool listing ---

func cmdPool(args []string) error {
	fs := flag.NewFlagSet("pool", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, false)
	stateFilter := fs.String("state", "", "filter by state (available|candidate|degraded|quarantined|disabled)")
	sourceFilter := fs.String("source", "", "filter by source id")
	freeOnly := fs.Bool("free", false, "only free models")
	sortBy := fs.String("sort", pool.SortState,
		"order by: state|created|success|latency|calls|id")
	desc := fs.Bool("desc", false, "reverse the sort order")
	limit := fs.Int("limit", 0, "show at most N rows (0 = all matches)")
	offset := fs.Int("offset", 0, "skip the first N matches")
	jsonOut := fs.Bool("json", false, "emit JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	paths := newStateStore(cfg.StateDir, "")

	p := pool.NewWithPolicy(pool.DefaultPolicy())
	budget := probe.NewBudget()
	if err := restoreState(paths, p, budget, log); err != nil {
		return err
	}

	// The same query the admin API runs, so the CLI and the console cannot
	// drift apart on ordering, filtering or paging (FR-13.6). It used to be a
	// second copy of this filter loop.
	page := p.List(pool.ListOptions{
		State:    pool.State(*stateFilter),
		SourceID: *sourceFilter,
		FreeOnly: *freeOnly,
		Sort:     *sortBy,
		Desc:     *desc,
		Limit:    *limit,
		Offset:   *offset,
	})
	entries := page.Entries

	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{
			"count": len(entries), "total": page.Total, "by_state": p.CountByState(), "entries": entries,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	// total, not the pool size: with a filter or a page, "12 of 2000 entries"
	// is the number an operator can act on.
	fmt.Printf("%d of %d matches, %d in pool (states: %s)\n",
		len(entries), page.Total, p.Len(), formatCounts(p.CountByState()))
	fmt.Printf("%-46s %-12s %-22s %-8s %-6s %-6s %-6s %s\n",
		"MODEL", "STATE", "FREE EVIDENCE", "CTX", "CALLS", "OK%", "p50", "NEXT PROBE")
	for _, e := range entries {
		next := "-"
		if !e.Health.NextProbeAt.IsZero() {
			next = e.Health.NextProbeAt.UTC().Format("01-02 15:04")
		}
		ok := "-"
		if e.Stats.Calls > 0 {
			// Raw success ratio: the smoothed value is for scoring, and would
			// misreport a small sample to an operator.
			ok = fmt.Sprintf("%.0f", 100*float64(e.Stats.Success)/float64(e.Stats.Calls))
		}
		p50 := "-"
		if v := e.Stats.LatencyPercentile(0.5); v > 0 {
			p50 = fmt.Sprintf("%dms", v)
		}
		state := string(e.State)
		if e.Breaker.State == pool.BreakerOpen {
			state += "(brk)"
		}
		fmt.Printf("%-46s %-12s %-22s %-8d %-6d %-6s %-6s %s\n",
			truncate(e.ModelID, 46), state, e.FreeEvidence, e.ContextLength,
			e.Stats.Calls, ok, p50, next)
	}
	return nil
}

// --- management audit events ---

// cmdEvents prints the management audit stream (FR-14.11).
//
// It reads the same files the running server appends to, so an operator can
// answer "what changed, and who changed it" over ssh without an HTTP client.
// Reading never writes: opening the log here only expires files that are past
// their retention, which is the same cleanup a restart would do.
func cmdEvents(args []string) error {
	fs := flag.NewFlagSet("events", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, false)
	since := fs.String("since", "24h", "how far back to look: duration (24h) or RFC3339 timestamp")
	until := fs.String("until", "", "stop before this RFC3339 timestamp (default now)")
	actor := fs.String("actor", "", "only this actor: token | session | anonymous")
	route := fs.String("route", "", "only routes containing this substring")
	limit := fs.Int("limit", 50, "maximum events to print, newest first")
	jsonOut := fs.Bool("json", false, "emit JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	events, err := eventlog.Open(eventlog.Options{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.EventRetention(),
		MaxBytes:  cfg.Security.EventRotateBytes(),
	})
	if err != nil {
		return err
	}
	defer events.Close()

	filter := eventlog.Filter{Actor: *actor, Contains: *route, Limit: *limit}
	now := time.Now()
	filter.To = now
	switch {
	case *until != "":
		t, perr := time.Parse(time.RFC3339, *until)
		if perr != nil {
			return fmt.Errorf("until must be RFC3339: %w", perr)
		}
		filter.To = t
	case *since != "":
		t, derr := journal.ParseSince(*since, now)
		if derr != nil {
			return fmt.Errorf("since must be RFC3339 or a duration like 24h or 7d: %w", derr)
		}
		filter.From = t
	}

	result, err := events.Query(filter)
	if err != nil {
		return err
	}

	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{
			"count": len(result.Events), "files_read": result.FilesRead,
			"skipped": result.Skipped, "events": result.Events,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(result.Events) == 0 {
		fmt.Printf("no management events since %s\n", filter.From.UTC().Format(time.RFC3339))
	} else {
		fmt.Printf("%-20s %-10s %-6s %-30s %s\n", "WHEN", "ACTOR", "STATUS", "ROUTE", "PATH")
		for _, e := range result.Events {
			fmt.Printf("%-20s %-10s %-6d %-30s %s\n",
				e.At.UTC().Format("2006-01-02T15:04:05Z"),
				e.Actor, e.Status, truncate(e.Route, 30), e.Path)
		}
	}
	// A skipped line means a crash tore the last record of some file. Saying so
	// is the difference between "the trail is short" and "the trail is damaged",
	// and an operator has to be able to tell those apart.
	if result.Skipped > 0 {
		fmt.Printf("\nwarning: %d unreadable line(s) skipped across %d file(s) "+
			"(a crash mid-append leaves a partial record)\n", result.Skipped, result.FilesRead)
	}
	return nil
}

// --- request trace ---

// cmdRequests searches the persisted request trace (FR-13.4).
//
// It reads the same files the running server appends to, so an operator can
// answer "what happened to the request the client complained about" over ssh
// without an HTTP client. Reading never writes: opening the log only expires
// files past their retention.
func cmdRequests(args []string) error {
	fs := flag.NewFlagSet("requests", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, false)
	since := fs.String("since", "24h", "how far back to look: duration (24h) or RFC3339 timestamp")
	until := fs.String("until", "", "stop before this RFC3339 timestamp (default now)")
	id := fs.String("id", "", "exact request id (the X-Request-Id the client was given)")
	model := fs.String("model", "", "substring of the requested or chosen model")
	status := fs.Int("status", 0, "exact HTTP status")
	keyID := fs.String("key", "", "exact calling key id")
	limit := fs.Int("limit", 20, "maximum rows, newest first")
	jsonOut := fs.Bool("json", false, "emit JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	trace, err := routes.OpenTrace(routes.TraceOptions{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.TraceRetention(),
		MaxBytes:  cfg.Security.TraceRotateBytes(),
	})
	if err != nil {
		return err
	}
	defer trace.Close()

	now := time.Now()
	filter := routes.TraceFilter{
		RequestID: *id, Model: *model, Status: *status, KeyID: *keyID,
		Limit: *limit, To: now,
	}
	switch {
	case *until != "":
		t, perr := time.Parse(time.RFC3339, *until)
		if perr != nil {
			return fmt.Errorf("until must be RFC3339: %w", perr)
		}
		filter.To = t
	case *since != "":
		t, derr := journal.ParseSince(*since, now)
		if derr != nil {
			return fmt.Errorf("since must be RFC3339 or a duration like 24h or 7d: %w", derr)
		}
		filter.From = t
	}

	result, err := trace.Query(filter)
	if err != nil {
		return err
	}

	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{
			"count": len(result.Decisions), "files_read": result.FilesRead,
			"skipped": result.Skipped, "requests": result.Decisions,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(result.Decisions) == 0 {
		fmt.Printf("no matching requests since %s\n", filter.From.UTC().Format(time.RFC3339))
	} else {
		fmt.Printf("%-20s %-6s %-8s %-34s %s\n", "WHEN", "STATUS", "MS", "REQUESTED", "CHOSEN")
		for _, d := range result.Decisions {
			chosen := d.Chosen
			if chosen == "" {
				chosen = "(none)"
			}
			fmt.Printf("%-20s %-6d %-8d %-34s %s\n",
				d.At.UTC().Format("2006-01-02T15:04:05Z"),
				d.Status, d.LatencyMS,
				truncate(orDash(d.RequestedModel), 34),
				truncate(chosen, 40))
			// The id is printed because it is what a client quotes back, and
			// searching by it is the whole point of persisting the trace.
			fmt.Printf("    %s  %s", d.ID, d.Source)
			if d.Stream {
				fmt.Printf("  stream")
			}
			if d.TTFTMS > 0 {
				fmt.Printf("  ttft=%dms", d.TTFTMS)
			}
			fmt.Println()
		}
	}
	if result.Skipped > 0 {
		fmt.Printf("\nwarning: %d unreadable line(s) skipped across %d file(s) "+
			"(a crash mid-flush can leave a partial record)\n", result.Skipped, result.FilesRead)
	}
	return nil
}

// orDash renders an empty string as a dash, for table output.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// --- task run history ---

// cmdTasks prints the persisted job run history (FR-7.6, FR-13.5).
//
// The default view is the failures, which is the reason the history is persisted
// at all: "-failed" answers "did anything break while I was away" even across a
// restart, when the in-memory history is empty.
func cmdTasks(args []string) error {
	fs := flag.NewFlagSet("tasks", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, false)
	since := fs.String("since", "7d", "how far back to look: duration (168h) or RFC3339 timestamp")
	until := fs.String("until", "", "stop before this RFC3339 timestamp (default now)")
	jobName := fs.String("job", "", "only this job name")
	failedOnly := fs.Bool("failed", false, "only runs that reported an error")
	limit := fs.Int("limit", 20, "maximum runs, newest first")
	jsonOut := fs.Bool("json", false, "emit JSON")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	store, err := sched.OpenHistory(sched.HistoryOptions{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.JobHistoryRetention(),
		MaxBytes:  cfg.Security.JobHistoryRotateBytes(),
	})
	if err != nil {
		return err
	}
	defer store.Close()

	now := time.Now()
	filter := sched.HistoryFilter{Job: *jobName, FailedOnly: *failedOnly, Limit: *limit, To: now}
	switch {
	case *until != "":
		t, perr := time.Parse(time.RFC3339, *until)
		if perr != nil {
			return fmt.Errorf("until must be RFC3339: %w", perr)
		}
		filter.To = t
	case *since != "":
		t, derr := journal.ParseSince(*since, now)
		if derr != nil {
			return fmt.Errorf("since must be RFC3339 or a duration like 24h or 7d: %w", derr)
		}
		filter.From = t
	}

	result, err := store.Query(filter)
	if err != nil {
		return err
	}

	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{
			"count": len(result.Runs), "files_read": result.FilesRead,
			"skipped": result.Skipped, "runs": result.Runs,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(result.Runs) == 0 {
		if *failedOnly {
			fmt.Printf("no failed runs since %s\n", filter.From.UTC().Format(time.RFC3339))
		} else {
			fmt.Printf("no runs since %s\n", filter.From.UTC().Format(time.RFC3339))
		}
		return nil
	}
	fmt.Printf("%-20s %-10s %-9s %s\n", "STARTED", "JOB", "DURATION", "RESULT")
	for _, r := range result.Runs {
		outcome := "ok"
		if r.Err != "" {
			outcome = "FAILED: " + r.Err
		} else if r.Summary != "" {
			outcome = r.Summary
		}
		fmt.Printf("%-20s %-10s %-9s %s\n",
			r.StartedAt.UTC().Format("2006-01-02T15:04:05Z"),
			truncate(r.Job, 10), r.Duration.Round(time.Millisecond), truncate(outcome, 90))
	}
	if result.Skipped > 0 {
		fmt.Printf("\nwarning: %d unreadable line(s) skipped across %d file(s) "+
			"(a crash mid-append leaves a partial record)\n", result.Skipped, result.FilesRead)
	}
	return nil
}

// --- key check ---

func cmdCheckKey(args []string) error {
	fs := flag.NewFlagSet("check-key", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	sourceID := fs.String("source", "", "only check this source id")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var failed int
	for _, s := range cfg.Sources {
		if *sourceID != "" && s.ID != *sourceID {
			continue
		}
		if !s.IsEnabled() {
			fmt.Printf("%-16s disabled\n", s.ID)
			continue
		}

		provider := catalog.ProviderFor(catalog.KindForType(s.Type), catalogOptions(s, openSecrets(cfg, log), nil))
		res, err := sourceSelfCheck(ctx, provider)
		if err != nil {
			// Not every relay exposes a quota endpoint; that is not fatal, but a
			// source that cannot even list models is worth flagging.
			fmt.Printf("%-16s type=%-18s check unavailable: %v\n", s.ID, s.Type, err)
			failed++
			continue
		}
		if res.hasKey {
			fmt.Printf("%-16s label=%s free_tier=%v remaining=%.4f limit=%.4f",
				s.ID, res.key.Label, res.key.IsFreeTier, res.key.LimitRemaining, res.key.Limit)
			if res.key.FreeDaily.Limit > 0 {
				fmt.Printf(" free_daily=%d/%d remaining=%d",
					res.key.FreeDaily.Used, res.key.FreeDaily.Limit, res.key.FreeDaily.Remaining)
			}
			fmt.Println()
			continue
		}
		fmt.Printf("%-16s type=%-18s catalog=%d usable=%d credential_verified=%v (%s)\n",
			s.ID, s.Type, res.check.CatalogModels, res.check.UsableModels,
			res.check.CredentialVerified, res.check.Detail)
	}
	if failed > 0 && failed == len(cfg.Sources) {
		return errors.New("no source responded to the key check")
	}
	return nil
}

// --- init ---

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, false)
	fs.Parse(args)

	path := cf.configPath
	if path == "" {
		path = "config.json"
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists; refusing to overwrite", path)
	}

	cfg := config.Sample()
	// Spell the tuning knobs out in the example so they are discoverable; the
	// values come from the routing defaults themselves, not from a copy.
	w := router.DefaultWeights()
	b := pool.DefaultBreakerPolicy()
	cfg.Policy.Weights = &config.WeightsConfig{
		Newest: w.Newest, Success: w.Success, Latency: w.Latency,
		ContextFit: w.ContextFit, Manual: w.Manual,
		TargetLatencyMS:         w.TargetLatencyMS,
		RecentFailWindowSeconds: int(w.RecentFailWindow / time.Second),
	}
	cfg.Policy.Penalties = &config.PenaltiesConfig{
		RateLimit: w.PenaltyRateLimit, RecentFail: w.PenaltyRecentFail,
	}
	cfg.Policy.Breaker = &config.BreakerConfig{
		MinSamples:         b.MinSamples,
		ErrorRate:          b.ErrorRate,
		CooldownSeconds:    int(b.BaseCooldown / time.Second),
		MaxCooldownSeconds: int(b.MaxCooldown / time.Second),
		ProbeWindowSeconds: int(b.ProbeWindow / time.Second),
	}

	// Spell out the effective protocols too, so the example shows what each
	// source type defaults to (OpenRouter serves both wire formats).
	for i := range cfg.Sources {
		cfg.Sources[i].Protocols = cfg.Sources[i].EffectiveProtocols()
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", path)
	return nil
}

// --- serving ---

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	bind := fs.String("bind", "", "listen interface (overrides config)")
	port := fs.Int("port", 0, "listen port (overrides config)")
	discoverOnStart := fs.Bool("discover-on-start", true, "run discovery once at startup")
	probeOnStart := fs.Bool("probe-on-start", false, "run a probe cycle once at startup")
	seedModels := fs.String("models", "", "comma-separated model ids to seed instead of discovering")
	fs.Parse(args)

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	if *bind != "" {
		cfg.Server.Bind = *bind
	}
	if *port != 0 {
		cfg.Server.Port = *port
	}
	// configFile(cf) is the same resolution configPath below performs, so the
	// store is wired to the very file this process was started with.
	paths := newStateStore(cfg.StateDir, configFile(cf))

	p := pool.NewWithPolicy(pool.DefaultPolicy())
	budget := probe.NewBudget()
	if err := restoreState(paths, p, budget, log); err != nil {
		return err
	}

	secrets := openSecrets(cfg, log)
	reg, missing := buildRegistry(cfg, secrets, log)
	for _, m := range missing {
		log.Warn("no credentials for source", "source", m)
	}

	prober := &probe.Prober{
		Pool:         p,
		Registry:     reg,
		Budget:       budget,
		Log:          log,
		HTTPClient:   upstream.NewHTTPClient(),
		Concurrency:  cfg.Probe.Concurrency,
		Timeout:      cfg.ProbeTimeout(),
		DailyL2Limit: cfg.Probe.Limit(),
		L2Limit:      sourceL2Limit(cfg),
		ReserveFree:  cfg.Probe.ReserveFree(),
		TrustL1:      cfg.Probe.TrustL1Enabled(),
		Levels:       cfg.Probe.Levels,
	}

	// --- M4: client keys, observability and the management surface ---
	// The audit stream opens before anything can write through the admin API, so
	// there is no window in which a management change happens unrecorded. A
	// failure to open is fatal: silently running without an audit trail would
	// make the log's absence indistinguishable from "nothing happened", which is
	// the one conclusion an audit log must never support.
	eventLog, err := eventlog.Open(eventlog.Options{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.EventRetention(),
		MaxBytes:  cfg.Security.EventRotateBytes(),
	})
	if err != nil {
		return fmt.Errorf("open event log: %w", err)
	}
	defer func() {
		if cerr := eventLog.Close(); cerr != nil {
			log.Warn("closing the event log failed", "err", cerr)
		}
	}()
	log.Info("event log ready",
		"path", filepath.Join(cfg.StateDir, eventlog.FileName),
		"retention_days", cfg.Security.EventRetentionDays,
		"rotate_bytes", cfg.Security.EventRotateBytes())

	keysStore := auth.NewStore(auth.DefaultPath(cfg.StateDir))
	if err := keysStore.Load(); err != nil {
		return keysLoadError(err, cfg.StateDir)
	}

	// The account directory (FR-14.1). A missing file is normal — the first run has
	// no accounts, and T7 mints the initial administrator — but a *corrupt* one is
	// fatal, for the same reason the key file is: a directory that cannot be read
	// leaves the set of administrators unknown, and continuing would either lock
	// everyone out or, once T7 lands, mint a second admin next to the ones already
	// there. Both are worse than refusing to start with a message naming the file.
	accounts := account.New(account.DefaultPath(cfg.StateDir))
	if err := accounts.Load(); err != nil {
		return accountsLoadError(err, cfg.StateDir)
	}
	if accounts.Len() == 0 {
		log.Info("no accounts yet; the admin token is the only way in until one is created",
			"path", account.DefaultPath(cfg.StateDir))
	} else {
		log.Info("accounts loaded", "users", accounts.Len(), "admins", countAdmins(accounts),
			"path", account.DefaultPath(cfg.StateDir))
	}

	// Login backoff (FR-14.5). The state is in memory on purpose: a restart is a
	// legitimate way to clear a lockout, and a persisted failure count would make a
	// lockout survive the very restart an operator reaches for.
	throttle := account.NewThrottle(cfg.Security.LoginThrottlePolicy())
	log.Info("login backoff ready",
		"account_failures", throttle.Policy.AccountFailures,
		"base", throttle.Policy.AccountBase,
		"max", throttle.Policy.AccountMax,
		"ip_failures", throttle.Policy.IPFailures,
		"decay", throttle.Policy.Decay)

	// Mint the first administrator if there is none (FR-14.3). Idempotent: a
	// directory that already has an active admin is left alone, which is what makes
	// it safe to run on every start.
	boot, err := accounts.Bootstrap()
	if err != nil {
		return fmt.Errorf("bootstrap the first administrator: %w", err)
	}
	if boot.Created {
		// The password is printed exactly once, here. It is never stored — only its
		// PBKDF2 hash is — so no restart can reprint it, and there is nothing to
		// rotate except by this account changing it. A restart before the operator
		// reads the log therefore loses the password; the token channel is the way
		// back in, and the operator can then run `accounts` to set a new one.
		//
		// The warning lines are what an operator actually greps for, so the value is
		// repeated there rather than only in a pretty table nobody scrolls to.
		log.Warn("=" + strings.Repeat("=", 66))
		log.Warn("INITIAL ADMINISTRATOR CREATED — this password is shown ONCE and is not stored",
			"username", boot.User.Username, "id", boot.User.ID)
		log.Warn("password: "+boot.Password, "username", boot.User.Username)
		log.Warn("You must change it at your first login; until then only the password "+
			"endpoint and logout are available.", "username", boot.User.Username)
		log.Warn("If you lose it, the admin token (GW_ADMIN_TOKEN) still works.")
		log.Warn("=" + strings.Repeat("=", 66))
		if err := accounts.Save(); err != nil {
			// A password that was printed but not persisted is the worst outcome: the
			// log now holds a credential nobody can use. Refusing to continue makes
			// that visible immediately instead of at the operator's next login.
			return fmt.Errorf("persist the bootstrapped administrator: %w", err)
		}
	}
	// Record this process as the state owner, so CLI commands can tell that a
	// live server holds the pool.
	if pid, busy := liveOwner(cfg.StateDir); busy {
		log.Warn("another gateway is already running with this state directory; "+
			"two live writers share one state file and are unsupported",
			"owner_pid", pid, "state_dir", cfg.StateDir)
	}
	if err := writeLock(cfg.StateDir); err != nil {
		log.Warn("could not write the state lock file", "state_dir", cfg.StateDir, "err", err)
	}
	defer removeLock(cfg.StateDir)

	keyWatch := newKeyReloader(auth.DefaultPath(cfg.StateDir), keysStore)
	guard := auth.NewGuard(keysStore, cfg.Security.ClientKeysRequired())
	// A key created by the CLI lands on disk while this process is running; a
	// failed credential re-reads the file before it is rejected, so
	// "create a key, then call the gateway" works on the first attempt.
	guard.Refresh = func() { keyWatch.reloadIfChanged(log) }
	if !cfg.Security.ClientKeysRequired() {
		log.Warn("client key enforcement is OFF; anyone who can reach this port can spend your upstream quota",
			"enable_with", `security.require_client_key = true`)
	}

	metricsReg := metrics.New()
	metricsReg.SetStateSources(
		func() map[pool.State]int { return p.CountByState() },
		func() []pool.SourceHealth { return p.SourceHealths() },
		keysStore.Len,
	)
	routeLog := routes.New(cfg.Security.RouteLogSize)

	// The durable request trace (FR-13.4). Opening it is fatal on failure for the
	// same reason the audit log is: a trace that silently records nothing leaves
	// an operator with an empty history that looks exactly like "no requests
	// happened", which is the one conclusion the trace must never support.
	traceStore, err := routes.OpenTrace(routes.TraceOptions{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.TraceRetention(),
		MaxBytes:  cfg.Security.TraceRotateBytes(),
	})
	if err != nil {
		return fmt.Errorf("open request trace: %w", err)
	}
	defer func() {
		// Close flushes, so a clean shutdown loses nothing. A machine-level power
		// cut can lose at most one persist interval, which is the deliberate
		// trade for not putting an fsync on the request path.
		if cerr := traceStore.Close(); cerr != nil {
			log.Warn("closing the request trace failed", "err", cerr)
		}
	}()
	routeLog.AttachTrace(traceStore)

	// Repopulate the ring from disk, so a request id a client was given before a
	// restart still resolves through GET /admin/api/requests/{id}.
	if restored, err := traceStore.Restore(cfg.Security.RouteLogSize); err != nil {
		log.Warn("could not restore the request trace ring", "err", err)
	} else if n := routeLog.Warm(restored); n > 0 {
		log.Info("request trace restored", "decisions", n, "path", routes.TracePath(cfg.StateDir))
	}
	log.Info("request trace ready",
		"path", routes.TracePath(cfg.StateDir),
		"retention_days", cfg.Security.TraceRetentionDays,
		"rotate_bytes", cfg.Security.TraceRotateBytes())

	adminToken := resolveAdminToken(cfg, log)
	adminAuth := auth.NewAdminAuth(adminToken)
	if !adminAuth.Enabled() {
		log.Warn("management API and console are disabled: no admin token")
	} else if os.Getenv(cfg.Security.AdminEnv()) == "" {
		log.Info("console and management API ready",
			"url", "http://"+cfg.Server.Addr()+"/admin/",
			"token_file", filepath.Join(cfg.StateDir, "admin-token"),
			"env_override", cfg.Security.AdminEnv())
	}

	// The configuration is owned here and guarded, so the admin API and the
	// request path never race each other.
	var cfgMu sync.Mutex
	cfgPtr := &cfg
	getConfig := func() config.Config {
		cfgMu.Lock()
		defer cfgMu.Unlock()
		return *cfgPtr
	}

	// Where admin edits are written back to. Empty in synthetic mode.
	configPath := configFile(cf)
	currentCfg := getConfig()

	var lastRev persistedRevs
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	seed := func(ctx context.Context) error {
		liveCfg := getConfig()
		if *seedModels != "" {
			for _, id := range strings.Split(*seedModels, ",") {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				s := liveCfg.Sources[0]
				p.Upsert(pool.Entry{
					ID:            pool.EntryID(s.ID, id),
					Source:        pool.Source{ID: s.ID, Name: s.Name, BaseURL: s.BaseURL},
					ModelID:       id,
					DisplayName:   id,
					Canonical:     id,
					IsFree:        true,
					FreeEvidence:  "manual",
					ContextLength: 0,
					State:         discoveredState(cfg),
				})
			}
			log.Info("pool seeded from -models", "entries", p.Len())
			return nil
		}
		var total int
		secrets := openSecrets(cfg, log)
		for _, s := range cfg.Sources {
			if !s.IsEnabled() {
				continue
			}
			inserted, updated, free, pruned, err := discoverSource(ctx, log, cfg, s, secrets, p, discoveredState(cfg))
			if err != nil {
				log.Warn("discovery failed", "source", s.ID, "err", err)
				continue
			}
			total += free
			log.Info("discovery complete", "source", s.ID, "free_models", free, "inserted", inserted, "updated", updated, "pruned", pruned)
		}
		if total == 0 {
			return errors.New("no free models discovered from any enabled source")
		}
		return nil
	}

	if *discoverOnStart {
		if err := seed(ctx); err != nil {
			log.Warn("initial discovery failed; serving with the restored pool", "err", err)
		}
	}

	scheduler := sched.New(log, 50)

	// Task run history on disk (FR-7.6, FR-13.5). Fatal on failure for the same
	// reason the other two histories are: a history that silently records nothing
	// leaves an operator with an empty list that looks exactly like "nothing
	// failed", which is the one conclusion it must never support.
	jobHistory, err := sched.OpenHistory(sched.HistoryOptions{
		Dir:       cfg.StateDir,
		Retention: cfg.Security.JobHistoryRetention(),
		MaxBytes:  cfg.Security.JobHistoryRotateBytes(),
	})
	if err != nil {
		return fmt.Errorf("open job history: %w", err)
	}
	defer func() {
		if cerr := jobHistory.Close(); cerr != nil {
			log.Warn("closing the job history failed", "err", cerr)
		}
	}()
	scheduler.AttachHistory(jobHistory)
	if restored, err := jobHistory.Restore(50); err != nil {
		log.Warn("could not restore the job run history", "err", err)
	} else if n := scheduler.WarmHistory(restored); n > 0 {
		log.Info("job run history restored", "runs", n, "path", sched.HistoryPath(cfg.StateDir))
	}
	log.Info("job run history ready",
		"path", sched.HistoryPath(cfg.StateDir),
		"retention_days", cfg.Security.JobRetentionDays,
		"rotate_bytes", cfg.Security.JobHistoryRotateBytes())
	if err := scheduler.Add(sched.Job{
		Name: "discover", Interval: currentCfg.DiscoveryInterval(), RunOnStart: false,
		Run: func(ctx context.Context) error { return seed(ctx) },
	}); err != nil {
		return err
	}

	if cfg.Probe.IsEnabled() {
		if err := scheduler.Add(sched.Job{
			Name: "probe", Interval: currentCfg.ProbeInterval(), RunOnStart: *probeOnStart,
			Run: func(ctx context.Context) error {
				report := prober.Run(ctx, probe.Options{})
				if report.Probed == 0 && report.Considered == 0 {
					log.Info("probe cycle: nothing due")
				}
				return nil
			},
		}); err != nil {
			return err
		}
	}

	// Client keys are re-read on a short interval of their own. A key minted by
	// the CLI while the server is running must become usable in about a second,
	// not whenever the 30s state flush happens to fire: an operator who creates
	// a key and immediately calls the gateway would otherwise see an
	// unexplained 401.
	if keysStore != nil {
		if err := scheduler.Add(sched.Job{
			Name: "keys", Interval: keyReloadInterval, RunOnStart: true, Quiet: true,
			Run: func(ctx context.Context) error {
				keyWatch.reloadIfChanged(log)
				return nil
			},
		}); err != nil {
			return err
		}
	}

	if err := scheduler.Add(sched.Job{
		Name: "persist", Interval: currentCfg.PersistInterval(), RunOnStart: true,
		Run: func(ctx context.Context) error {
			_, stateErr := persistState(paths, p, budget, &lastRev, log, false)
			keysErr := persistKeys(keysStore)
			// Accounts are mutated on the admin request path (password, disable,
			// role), not by a job, so the periodic save is the backstop for anything
			// that did not persist itself. A password change saves immediately; this
			// catches the rest without rewriting users.json every tick.
			if wrote, err := accounts.SaveIfDirty(); err != nil {
				log.Warn("could not persist the account directory", "err", err)
				keysErr = errors.Join(keysErr, err)
			} else if wrote {
				log.Info("account directory persisted", "users", accounts.Len())
			}
			// The trace is buffered rather than fsynced per request, so this is
			// where it reaches the disk. Bounding the loss window to one persist
			// interval is what makes that trade acceptable. A failure is reported
			// for the same reason: a trace that silently stops recording looks
			// exactly like a trace with nothing to report.
			traceErr := traceStore.Flush()
			if traceErr != nil {
				log.Warn("flushing the request trace failed", "err", traceErr)
			}
			return errors.Join(stateErr, keysErr, traceErr)
		},
	}); err != nil {
		return err
	}

	if err := scheduler.Start(ctx); err != nil {
		return err
	}
	defer scheduler.Stop()

	weights, breakerPolicy := routingConfig(cfg)
	p.SetBreakerPolicy(breakerPolicy)
	rt := router.New(router.Options{
		Pool:              p,
		Weights:           weights,
		OnlyFree:          cfg.Policy.FreeOnly(),
		IncludeUnverified: !cfg.Policy.ProbeRequired(),
		Policies:          buildPolicies(cfg),
		MinSourceSamples:  breakerPolicy.MinSamples,
		SourceErrorRate:   breakerPolicy.ErrorRate,
	})

	server := &gateway.Server{
		Router:       rt,
		Pool:         p,
		Keys:         keysStore,
		Metrics:      metricsReg,
		RouteLog:     routeLog,
		Log:          log,
		MaxAttempts:  currentCfg.Policy.MaxAttempts,
		MaxBodyBytes: currentCfg.Security.MaxBodyBytes,
		// The full build identity, not just the release name: verify.sh compares
		// this against /opt/llm-freepool/VERSION, so an exact match proves the
		// running process and the installed file are the same build. A forgotten
		// field would report an empty version, which the same check catches.
		Version: buildinfo.Describe(),
	}
	server.SetSources(reg)

	ops := &adminOps{
		log:         log,
		cfg:         getConfig,
		pool:        p,
		budget:      budget,
		prober:      prober,
		registry:    server.Sources,
		router:      rt,
		secrets:     secrets,
		setRegistry: server.SetSources,
	}
	var adminSrv *admin.Server
	updateConfig := func(mutate func(*config.Config) error) error {
		cfgMu.Lock()
		// Mutate a copy first and validate it before it becomes live. Without this,
		// a rejected edit would still have changed the running configuration (the
		// handler's mutation had already landed), so the API would report an error
		// while the gateway behaved as if it had succeeded.
		next := cfgPtr.Clone()
		if err := mutate(&next); err != nil {
			cfgMu.Unlock()
			return err
		}
		if err := next.Validate(); err != nil {
			cfgMu.Unlock()
			return err
		}
		*cfgPtr = next
		snapshot := next
		cfgMu.Unlock()

		// Persist through the state abstraction rather than calling config.Save
		// directly, so a future backend owns this write too (FR-13.1). The guard
		// is the pre-existing behaviour: with no config file there is nothing to
		// write, and inventing a path here would create one.
		if configPath != "" {
			if err := paths.Config.SaveConfig(snapshot); err != nil {
				return err
			}
		}
		return ops.ApplyConfig()
	}

	adminSrv = &admin.Server{
		Accounts:     accounts,
		Throttle:     throttle,
		GetConfig:    getConfig,
		UpdateConfig: updateConfig,
		Ops:          ops,
		Pool:         p,
		Keys:         keysStore,
		Budget:       budget,
		Scheduler:    scheduler,
		RouteLog:     routeLog,
		Metrics:      metricsReg,
		Registry:     server.Sources(),
		Secrets:      secrets,
		Events:       eventLog,
		Version:      buildinfo.Version,
		Started:      time.Now(),
		Log:          log,
	}

	root := http.NewServeMux()
	root.Handle("/metrics", metricsReg.Handler())
	if adminAuth.Enabled() {
		root.Handle("/admin/api/", adminSrv.Routes(adminAuth))
		root.Handle("/admin/", web.Handler("/admin"))
		root.Handle("/admin", http.RedirectHandler("/admin/", http.StatusFound))
	}
	root.Handle("/", guard.Middleware(server.Routes()))

	httpSrv := &http.Server{
		Addr:              currentCfg.Server.Addr(),
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: SSE streams must stay open (D8).
	}

	counts := p.CountByState()
	log.Info("gateway listening",
		"addr", currentCfg.Server.Addr(),
		"version", buildinfo.Describe(),
		"state_dir", cfg.StateDir,
		"sources", reg.Len(),
		"pool_size", p.Len(),
		"pool_available", counts[pool.StateAvailable],
		"only_free", currentCfg.Policy.FreeOnly(),
		"require_probe_pass", currentCfg.Policy.ProbeRequired(),
		"client_keys_required", currentCfg.Security.ClientKeysRequired(),
		"admin_api", adminAuth.Enabled(),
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
	err = httpSrv.Shutdown(shutdownCtx)
	// Shutdown: the error is already logged and the process is on its way out.
	_, _ = persistState(paths, p, budget, &lastRev, log, true)
	return err
}
