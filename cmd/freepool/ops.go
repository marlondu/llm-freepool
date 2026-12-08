package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"llm-freepool/internal/admin"
	"llm-freepool/internal/auth"
	"llm-freepool/internal/catalog"
	"llm-freepool/internal/config"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/probe"
	"llm-freepool/internal/router"
	"llm-freepool/internal/secretstore"
	"llm-freepool/internal/upstream"
)

// adminOps implements admin.Operations against the running server, which owns
// the catalog clients, the prober and the live registry.
type adminOps struct {
	log      logger
	cfg      func() config.Config
	pool     *pool.Pool
	budget   *probe.Budget
	prober   *probe.Prober
	registry func() *upstream.Registry
	router   *router.Router
	// secrets is the encrypted credential store (D23).
	secrets *secretstore.Store
	// setRegistry swaps the registry used by the request path.
	setRegistry func(*upstream.Registry)
	discover    func(ctx context.Context, cfg config.Config, sourceID string) (admin.DiscoverResult, error)
}

func (o *adminOps) ApplyConfig() error {
	cfg := o.cfg()

	// Rebuild the upstream registry so edits to sources, protocols and limits
	// take effect without a restart.
	reg, missing := buildRegistry(cfg, o.secrets, o.log)
	for _, m := range missing {
		o.log.Warn("no credentials for source", "source", m)
	}
	o.setRegistry(reg)

	// Sync pool entries with the new source set: disable what was turned off,
	// and drop entries whose source disappeared.
	known := map[string]bool{}
	for _, src := range cfg.Sources {
		known[src.ID] = true
		o.pool.SetSourceEnabled(src.ID, src.IsEnabled())
	}
	for _, e := range o.pool.All() {
		if !known[e.Source.ID] {
			o.pool.RemoveSource(e.Source.ID)
			break
		}
	}

	// Retune routing weights and the breaker policy.
	weights, breakerPolicy := routingConfig(cfg)
	o.pool.SetBreakerPolicy(breakerPolicy)
	o.router.Update(func(opts *router.Options) {
		opts.Weights = weights
		opts.OnlyFree = cfg.Policy.FreeOnly()
		opts.IncludeUnverified = !cfg.Policy.ProbeRequired()
		opts.MinSourceSamples = breakerPolicy.MinSamples
		opts.SourceErrorRate = breakerPolicy.ErrorRate
		// Replacing the whole slice (rather than editing elements) is what keeps
		// the snapshot safe for concurrent readers; see router.Options.Policies.
		opts.Policies = buildPolicies(cfg)
	})

	// Probing parameters that the prober reads per run.
	o.prober.DailyL2Limit = cfg.Probe.Limit()
	o.prober.L2Limit = sourceL2Limit(cfg)
	o.prober.ReserveFree = cfg.Probe.ReserveFree()
	o.prober.TrustL1 = cfg.Probe.TrustL1Enabled()
	o.prober.Levels = cfg.Probe.Levels
	o.prober.Concurrency = cfg.Probe.Concurrency
	o.prober.Timeout = cfg.ProbeTimeout()

	o.log.Info("configuration applied",
		"sources", len(cfg.Sources), "only_free", cfg.Policy.FreeOnly(),
		"require_probe_pass", cfg.Policy.ProbeRequired())
	return nil
}

func (o *adminOps) Discover(ctx context.Context, sourceID string) (admin.DiscoverResult, error) {
	cfg := o.cfg()
	result := admin.DiscoverResult{}
	state := discoveredState(cfg)

	for _, src := range cfg.Sources {
		if sourceID != "" && src.ID != sourceID {
			continue
		}
		if !src.IsEnabled() {
			continue
		}
		inserted, updated, free, pruned, err := discoverSource(ctx, o.log, cfg, src, o.secrets, o.pool, state)
		if err != nil {
			return result, err
		}
		result.Source = src.ID
		result.Free += free
		result.Inserted += inserted
		result.Updated += updated
		result.Pruned += pruned
	}
	if result.Source == "" && sourceID != "" {
		return result, fmt.Errorf("unknown or disabled source %q", sourceID)
	}
	return result, nil
}

func (o *adminOps) Probe(ctx context.Context, modelID string, force bool) (probe.Report, error) {
	if modelID == "" {
		return o.prober.Run(ctx, probe.Options{Force: force}), nil
	}
	entry, ok := o.pool.Get(modelID)
	if !ok {
		return probe.Report{}, fmt.Errorf("unknown model entry %q", modelID)
	}
	// Probe exactly this entry. Passing EntryID (rather than filtering results
	// afterwards) matters: the prober reserves budget while building the queue,
	// so a source-wide run would spend the budget on every other model first.
	// Force only skips the NextProbeAt wait; the daily budget still applies.
	return o.prober.Run(ctx, probe.Options{
		Force:    true,
		SourceID: entry.Source.ID,
		EntryID:  entry.ID,
	}), nil
}

func (o *adminOps) TestSource(ctx context.Context, sourceID string) (admin.SourceTest, error) {
	cfg := o.cfg()
	for _, src := range cfg.Sources {
		if sourceID != "" && src.ID != sourceID {
			continue
		}
		provider := catalog.ProviderFor(catalog.KindForType(src.Type), catalogOptions(src, o.secrets, upstream.NewHTTPClient()))
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		res, err := sourceSelfCheck(ctx, provider)
		cancel()

		result := admin.SourceTest{SourceID: src.ID, Type: src.Type}
		if err != nil {
			result.Error = err.Error()
			return result, nil
		}
		result.OK = true
		if res.hasKey {
			// Relays with a quota endpoint (OpenRouter) report the allowance too.
			result.Label = res.key.Label
			result.FreeTier = &res.key.IsFreeTier
			result.LimitRemaining = res.key.LimitRemaining
			result.Limit = res.key.Limit
			result.FreeDailyUsed = res.key.FreeDaily.Used
			result.FreeDailyLimit = res.key.FreeDaily.Limit
			result.FreeDailyRemaining = res.key.FreeDaily.Remaining
			result.CredentialVerified = true
			result.Detail = "quota endpoint answered"
			return result, nil
		}
		result.CatalogModels = res.check.CatalogModels
		result.UsableModels = res.check.UsableModels
		result.CredentialVerified = res.check.CredentialVerified
		result.Detail = res.check.Detail
		return result, nil
	}
	return admin.SourceTest{}, fmt.Errorf("unknown source %q", sourceID)
}

// --- key hot reload ---

// keyReloader watches the keys file so keys created by the CLI (or edited by
// hand) become usable without restarting the server.
type keyReloader struct {
	path  string
	store *auth.Store
	mtime time.Time
	size  int64
	// mode is tracked alongside mtime and size because losing read access does
	// not change the modification time. Without it, a file made unreadable
	// (wrong ownership after a root-run CLI) would go unnoticed until the next
	// write, and every key created in the meantime would silently fail.
	//
	// A pure chown that leaves content, mode and mtime untouched is still not
	// detectable through the portable os.FileInfo; the cost is only that new
	// keys wait for the next write, while already-loaded keys keep working.
	mode os.FileMode
	// lastErr de-duplicates warnings. The check runs every second, so an
	// unresolved problem (typically wrong file ownership) would otherwise
	// produce tens of thousands of identical lines and bury real events.
	lastErr string
}

// keyReloadInterval is how often the keys file is re-checked. It is much
// shorter than the state flush interval because a freshly minted key is
// useless until it is seen, and a missed key looks like a credential bug to the
// caller.
const keyReloadInterval = time.Second

func newKeyReloader(path string, store *auth.Store) *keyReloader {
	return &keyReloader{path: path, store: store}
}

// reloadIfChanged swaps in a new key set when the file moved on disk.
func (r *keyReloader) reloadIfChanged(log logger) {
	if r == nil || r.path == "" {
		return
	}
	info, err := os.Stat(r.path)
	if err != nil {
		return
	}
	if info.ModTime().Equal(r.mtime) && info.Size() == r.size &&
		info.Mode().Perm() == r.mode.Perm() && r.lastErr == "" {
		return
	}

	fresh := auth.NewStore(r.path)
	if err := fresh.Load(); err != nil {
		// Keep the keys already loaded: a half-written or unreadable file must
		// not lock every client out. Retry on the next tick, but say it once.
		// The usual cause is ownership: a CLI run as root used to leave a
		// root-owned keys.json that the service account cannot read.
		if msg := err.Error(); msg != r.lastErr {
			r.lastErr = msg
			log.Warn("could not reload the api keys file; keeping the keys already loaded",
				"path", r.path, "err", err,
				"hint", "check the file is owned by the service user (a CLI run as root can change ownership)")
		}
		return
	}
	if r.lastErr != "" {
		log.Info("api keys file became readable again", "path", r.path, "keys", fresh.Len())
		r.lastErr = ""
	}
	r.store.ReplaceFrom(fresh)
	r.mtime, r.size, r.mode = info.ModTime(), info.Size(), info.Mode()
	log.Info("api keys reloaded from disk", "path", r.path, "keys", fresh.Len())
}

// --- admin token bootstrap ---

// resolveAdminToken reads the admin token from the environment, or mints one
// into the state directory on first start so the console is usable out of the
// box without shipping a default credential.
func resolveAdminToken(cfg config.Config, log logger) string {
	env := cfg.Security.AdminEnv()
	if token := strings.TrimSpace(os.Getenv(env)); token != "" {
		return token
	}

	path := filepath.Join(cfg.StateDir, "admin-token")
	if data, err := os.ReadFile(path); err == nil {
		token := strings.TrimSpace(string(data))
		if token != "" {
			log.Info("admin token loaded from state file", "path", path, "env", env)
			return token
		}
	}

	token, err := auth.GenerateSecret()
	if err != nil {
		log.Error("could not generate an admin token; the console stays disabled", "err", err)
		return ""
	}
	if err := auth.EnsureDir(cfg.StateDir); err != nil {
		log.Error("could not create the state directory", "err", err)
		return ""
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		log.Error("could not persist the admin token; the console stays disabled", "err", err)
		return ""
	}
	log.Warn("generated a new admin token for the console and management API",
		"path", path, "env", env,
		"hint", "export "+env+"=$(cat "+path+") to reuse it from scripts")
	return token
}

// --- keys CLI ---

func cmdKeys(args []string) error {
	fs := newFlagSet("keys", args)
	var cf commonFlags
	addCommon(fs, &cf, false)
	action := fs.String("action", "list", "list|create|update|revoke|disable|enable|delete")
	label := fs.String("label", "", "label for a new key, or the new label for -action update")
	allowlist := fs.String("allow", "", "comma-separated model allowlist patterns (for example *:free)")
	rpm := fs.Int("rpm", 0, "requests-per-minute cap (0 = unlimited)")
	tokenCap := fs.Int("daily-tokens", 0, "daily token budget (0 = unlimited)")
	ttl := fs.Int("ttl", 0, "validity in seconds (0 = no expiry)")
	keyID := fs.String("id", "", "key id for update/revoke/disable/enable/delete")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Which flags the caller actually typed. update needs this because the
	// meaningful values include zero: "-rpm 0" means "remove the limit" and
	// "-daily-tokens 0" means "no daily cap", while their absence must mean "leave
	// it alone". Comparing against the defaults cannot tell those apart, so the
	// parsed flag set is walked instead.
	passed := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { passed[f.Name] = true })

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	store := auth.NewStore(auth.DefaultPath(cfg.StateDir))
	if err := store.Load(); err != nil {
		return err
	}

	switch *action {
	case "list":
		views := store.List()
		if len(views) == 0 {
			fmt.Println("no keys yet; create one with: freepool keys -action create -label laptop")
			return nil
		}
		fmt.Printf("%-14s %-16s %-14s %-8s %-22s %-6s %-10s %s\n",
			"ID", "LABEL", "OWNER", "ENABLED", "ALLOWLIST", "RPM", "DAILY CAP", "USAGE TODAY")
		for _, k := range views {
			allow := strings.Join(k.ModelAllowlist, ",")
			if allow == "" {
				allow = "(any)"
			}
			// The account id is long and meaningless to read, so show the tail —
			// enough to tell two owners apart at a glance. "system" is a word
			// rather than a blank so an unowned key cannot be mistaken for a column
			// that failed to render.
			owner := "system"
			if k.OwnerID != "" {
				owner = truncate(k.OwnerID, 14)
			}
			fmt.Printf("%-14s %-16s %-14s %-8v %-22s %-6d %-10d %d req / %d tok\n",
				k.ID, truncate(k.Label, 16), owner, k.Enabled, truncate(allow, 22), k.RPM, k.DailyTokenCap,
				k.Usage.Requests, k.Usage.Tokens)
		}
		return nil

	case "create":
		secret, view, err := store.Create(auth.CreateOptions{
			Label:          *label,
			ModelAllowlist: splitCSV(*allowlist),
			RPM:            *rpm,
			DailyTokenCap:  *tokenCap,
			TTL:            time.Duration(*ttl) * time.Second,
		})
		if err != nil {
			return err
		}
		if err := store.Save(); err != nil {
			return err
		}
		log.Info("client key created", "id", view.ID, "label", view.Label)
		// Print the secret as JSON so scripts can capture it.
		//
		// The limits are echoed back deliberately: the operator asked for
		// -rpm and -daily-tokens precisely because the endpoint is reachable
		// from outside, so "did my flag actually take effect?" must be answerable
		// from this output. A key created with an unintended limit is worse than
		// one created with none, because it looks protected.
		out := map[string]any{
			"id":              view.ID,
			"label":           view.Label,
			"secret":          secret,
			"model_allowlist": view.ModelAllowlist,
			"rpm_limit":       view.RPM,
			"daily_token_cap": view.DailyTokenCap,
			"enabled":         view.Enabled,
		}
		data, _ := json.Marshal(out)
		fmt.Println(string(data))
		// A CLI-created key is system-level: it has no owner, so it is visible to
		// administrators and to no ordinary account. §3.4 calls this out, and the
		// reason to print it is that the alternative is silent — an operator mints a
		// key for a colleague, hands over the secret, and neither of them can see
		// its usage or revoke it from the console.
		//
		// It goes to stderr so a script capturing the JSON secret on stdout is
		// unaffected.
		fmt.Fprintln(os.Stderr,
			"note: this key is system-level (no account owns it); an administrator "+
				"manages it from the console. Create keys in the console to have "+
				"them owned by an account.")
		return nil

	case "update":
		if *keyID == "" {
			return fmt.Errorf("-id is required for update")
		}
		view, err := store.Update(*keyID, func(k *auth.Key) error {
			if passed["label"] {
				k.Label = *label
			}
			if passed["allow"] {
				k.ModelAllowlist = splitCSV(*allowlist)
			}
			if passed["rpm"] {
				k.RPM = *rpm
			}
			if passed["daily-tokens"] {
				k.DailyTokenCap = *tokenCap
			}
			if passed["ttl"] {
				// Same meaning as create: 0 clears the expiry.
				if *ttl <= 0 {
					k.ExpiresAt = nil
				} else {
					exp := time.Now().Add(time.Duration(*ttl) * time.Second)
					k.ExpiresAt = &exp
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := store.Save(); err != nil {
			return err
		}
		// Echo the key's resulting state. An operator raising a cap needs to see
		// that it took effect, and reading it back off `keys -action list` means
		// parsing a table.
		out := map[string]any{
			"id":              view.ID,
			"label":           view.Label,
			"model_allowlist": view.ModelAllowlist,
			"rpm_limit":       view.RPM,
			"daily_token_cap": view.DailyTokenCap,
			"enabled":         view.Enabled,
			"usage_today": map[string]any{
				"requests": view.Usage.Requests,
				"tokens":   view.Usage.Tokens,
				"day":      view.Usage.Day,
			},
		}
		data, _ := json.Marshal(out)
		fmt.Println(string(data))
		return nil

	case "delete":
		if *keyID == "" {
			return fmt.Errorf("-id is required for delete")
		}
		// Show what is being destroyed before destroying it: delete also removes
		// the usage history, and that is not recoverable.
		if v, ok := store.Get(*keyID); ok {
			fmt.Printf("deleting %s (label=%q enabled=%v usage=%d req / %d tok on %s)\n",
				v.ID, v.Label, v.Enabled, v.Usage.Requests, v.Usage.Tokens, v.Usage.Day)
		}
		if err := store.Delete(*keyID); err != nil {
			return err
		}
		if err := store.Save(); err != nil {
			return err
		}
		fmt.Printf("delete: %s ok\n", *keyID)
		return nil

	case "revoke", "disable", "enable":
		if *keyID == "" {
			return fmt.Errorf("-id is required for %s", *action)
		}
		var err error
		if *action == "revoke" {
			err = store.Revoke(*keyID)
		} else {
			_, err = store.Update(*keyID, func(k *auth.Key) error {
				k.Enabled = *action == "enable"
				return nil
			})
		}
		if err != nil {
			return err
		}
		if err := store.Save(); err != nil {
			return err
		}
		fmt.Printf("%s: %s ok\n", *action, *keyID)
		return nil

	default:
		return fmt.Errorf("unknown action %q (list|create|update|revoke|disable|enable|delete)", *action)
	}
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
