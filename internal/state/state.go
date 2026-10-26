// Package state defines what the gateway persists and how, so that the
// file-backed implementation can be replaced without touching any caller
// (FR-13.1).
//
// Why an interface at all, when the state is currently three JSON files that work:
//
//   - Every caller used to reach into internal/store itself, which meant the
//     choice of backend was scattered across cmd/gateway, internal/auth and
//     internal/config. Replacing the backend would have meant touching all of
//     them at once, which is exactly the shape of change that is never made.
//   - The measured shape of the data argues for it: a single pool entry is
//     rewritten in full whenever any of its statistics change, and the console's
//     filtering and sorting had to be hand-written over a full in-memory copy
//     because the storage could not express them.
//
// The interfaces are deliberately small and one per artifact rather than one
// combined interface: a caller that only saves the pool should not have to
// pretend to implement budget or config persistence, and a future backend that
// stores them in one table should not be forced to expose four unrelated seams.
//
// Scope note: the on-disk *layout* of each artifact stays with its own domain
// package (internal/pool, internal/auth, internal/config define their own
// snapshots). This layer is about load/save seams, not about re-owning schemas.
// The one exception is documented on KeyStore.
package state

import (
	"errors"
	"fmt"
	"path/filepath"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/eventlog"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/routes"
	"llm-api-gateway/internal/sched"
	"llm-api-gateway/internal/store"
)

// PoolStore persists the model pool.
type PoolStore interface {
	// LoadPool returns the persisted pool, or store.ErrNotFound on a first run.
	// A damaged file is reported as an error alongside whatever could be
	// recovered, so the caller can decide: the gateway deliberately keeps
	// serving after a pool problem (NFR-2) rather than refusing to start.
	LoadPool() (pool.StateData, error)
	SavePool(pool.StateData) error
	// SavePoolStats writes only the hot plane (request statistics and breaker
	// state). It exists so that a request — the most frequent mutator in the
	// gateway — costs a few kilobytes instead of rewriting the whole pool
	// (FR-13.2). It is sound only because every change outside the request path
	// also bumps pool.MetaRevision, so the cold plane cannot go stale unnoticed.
	SavePoolStats(pool.StateData) error
}

// BudgetStore persists the probe budget, which caps how much upstream quota
// probing may spend (FR-3.2).
type BudgetStore interface {
	LoadBudget() (probe.BudgetData, error)
	SaveBudget(probe.BudgetData) error
}

// ConfigStore persists the running configuration (FR-12.1, FR-12.6).
type ConfigStore interface {
	LoadConfig() (config.Config, error)
	SaveConfig(config.Config) error
}

// KeyStore persists client API keys.
//
// The interface is about the operation the gateway needs; the file layout and
// the hashing stay inside internal/auth, which is where the credential rules
// belong. Extracting that IO into this package is deliberately deferred to the
// task that adds key ownership, because that is the change that has to touch the
// auth store anyway — doing it now would be a refactor with no consumer.
type KeyStore interface {
	Load() error
	Save() error
}

// EventStore is the management audit stream (FR-13.3, FR-14.11).
//
// It is the one interface here that Files does not implement. The audit log has a
// different shape from the state files — append-only, rotated, expired by age
// rather than rewritten with backups — so it lives in internal/eventlog and only
// the seam is declared here. Keeping the seam means the admin server records
// events against an interface, which is what lets its tests assert on audit
// records without touching a disk, and lets a future backend own the stream
// without a caller changing.
type EventStore interface {
	Append(eventlog.Event) error
	Query(eventlog.Filter) (eventlog.QueryResult, error)
	Close() error
}

// The file log is the default implementation of the audit seam.
var _ EventStore = (*eventlog.Log)(nil)

// TraceStore is the request trace (FR-13.4), the second history behind the
// interface layer. Like EventStore it is implemented by its own package rather
// than by Files, because the request trace has a different durability profile
// from a state file: it is written on the request path, so it is buffered and
// flushed by the persist schedule instead of being rewritten atomically.
type TraceStore interface {
	Record(routes.Decision) error
	Query(routes.TraceFilter) (routes.TraceResult, error)
	Flush() error
	Close() error
}

var _ TraceStore = (*routes.TraceStore)(nil)

// JobHistoryStore is the task run history (FR-13.5, FR-7.6), the third history
// behind the interface layer.
type JobHistoryStore interface {
	Record(sched.Run) error
	Query(sched.HistoryFilter) (sched.HistoryResult, error)
	Flush() error
	Close() error
}

var _ JobHistoryStore = (*sched.HistoryStore)(nil)

// UserStore is the account directory (FR-14.1, FR-13.1).
//
// It is declared here for the same reason as the histories: the admin surface and
// the login path depend on the *operations*, not on the file layout, and the hash
// format is internal/account's business. A future backend would satisfy this
// interface without a caller above cmd/gateway changing.
type UserStore interface {
	Load() error
	Save() error
	Verify(username, password string) (account.User, error)
	List() []account.View
}

var _ UserStore = (*account.Store)(nil)

// Files is the default, file-backed implementation of every interface here. It
// is the only implementation today and the reference for any future backend: a
// SQLite implementation would satisfy the same four interfaces without any
// caller above cmd/gateway changing.
//
// One type implements all four deliberately: it is the wiring object the
// application composes, while callers depend on the narrow interface they need
// (Go's idiom of small interfaces is preserved at the use site, not by splitting
// this type apart).
type Files struct {
	dir string
	// configPath overrides where the configuration lives. The gateway is
	// normally started with -config pointing into the state directory, but it may
	// be pointed anywhere, and a store that assumed the state directory would
	// then write the configuration to a second, unintended file. Keeping the
	// caller's path verbatim is the only behaviour that cannot surprise.
	configPath string
}

// NewFiles returns a file-backed store rooted at dir.
func NewFiles(dir string) *Files {
	return &Files{dir: dir, configPath: filepath.Join(dir, FileConfig)}
}

// WithConfigPath points configuration persistence at an explicit path, for a
// gateway started with -config outside the state directory.
func (f *Files) WithConfigPath(path string) *Files {
	if path != "" {
		f.configPath = path
	}
	return f
}

// Dir reports the state directory these files live in.
func (f *Files) Dir() string { return f.dir }

// Path returns the on-disk path of one artifact. Kept exported because the CLI
// prints these paths in warnings and the verify script asserts on them.
func (f *Files) Path(name string) string { return filepath.Join(f.dir, name) }

// ConfigPath reports where the configuration is read from and written to.
func (f *Files) ConfigPath() string { return f.configPath }

// File names, so that no caller hardcodes them.
const (
	FilePool   = "pool.json"
	FileBudget = "budget.json"
	FileKeys   = "keys.json"
	FileConfig = "config.json"
)

// Compile-time proof that the default implementation satisfies every interface.
// A future backend is held to the same bar.
var (
	_ PoolStore   = (*Files)(nil)
	_ BudgetStore = (*Files)(nil)
	_ ConfigStore = (*Files)(nil)
	_ KeyStore    = (*auth.Store)(nil)
)

// LoadPool reads the cold plane and overlays the hot plane.
//
// Backward compatibility is deliberate and total: a state directory written
// before the split has its statistics inline in pool.json and no stats.json.
// That is indistinguishable from "stats.json is missing", so both are read the
// same way — take the statistics the cold file carries. Nothing migrates, and an
// old state directory is read correctly by a new binary.
func (f *Files) LoadPool() (pool.StateData, error) {
	var cold pool.StateData
	if err := store.Load(f.Path(FilePool), &cold); err != nil {
		return cold, err
	}

	var hot hotFile
	switch err := store.Load(f.Path(FileStats), &hot); {
	case err == nil:
		return mergePlanes(cold, hot), nil
	case IsNotFound(err):
		// Either the pre-split layout, or the hot plane has not been written yet
		// (a crash between the two writes of the very first save). In both cases
		// the cold file's own statistics are the best answer available.
		return cold, nil
	default:
		// A damaged hot plane must not cost us the pool: report it so the caller
		// warns, and serve the cold plane with statistics reset. The pool's state
		// and health — the parts that decide what gets routed — stay intact.
		return cold, fmt.Errorf("pool statistics unreadable, continuing without them: %w", err)
	}
}

// SavePool writes both planes.
//
// The order is not arbitrary: the cold plane goes first. A crash between the two
// writes then costs statistics — which are estimates, rebuilt by the next
// requests — rather than the pool's state and health, which is the part that
// decides what gets routed.
func (f *Files) SavePool(data pool.StateData) error {
	cold, hot := splitPlanes(data)
	if err := store.Save(f.Path(FilePool), cold, store.DefaultBackups); err != nil {
		return fmt.Errorf("save pool: %w", err)
	}
	return f.saveHot(hot)
}

// SavePoolStats writes only the hot plane. See the interface comment for when
// this is safe to use instead of SavePool.
func (f *Files) SavePoolStats(data pool.StateData) error {
	_, hot := splitPlanes(data)
	return f.saveHot(hot)
}

func (f *Files) saveHot(hot hotFile) error {
	if err := store.Save(f.Path(FileStats), hot, store.DefaultBackups); err != nil {
		return fmt.Errorf("save pool statistics: %w", err)
	}
	return nil
}

func (f *Files) LoadBudget() (probe.BudgetData, error) {
	var data probe.BudgetData
	err := store.Load(f.Path(FileBudget), &data)
	return data, err
}

func (f *Files) SaveBudget(data probe.BudgetData) error {
	if err := store.Save(f.Path(FileBudget), data, store.DefaultBackups); err != nil {
		return fmt.Errorf("save probe budget: %w", err)
	}
	return nil
}

func (f *Files) LoadConfig() (config.Config, error) {
	var cfg config.Config
	err := store.Load(f.ConfigPath(), &cfg)
	return cfg, err
}

// SaveConfig delegates to config.Save, which owns the two rules that matter here:
// refuse an invalid configuration rather than persisting it (FR-12.6), and keep
// the human-edited file pretty. Delegating rather than repeating them means the
// CLI and the admin API cannot drift apart on either rule.
func (f *Files) SaveConfig(cfg config.Config) error {
	return config.Save(f.ConfigPath(), cfg)
}

// IsNotFound reports whether err means "no state yet", which is a normal first
// run rather than a problem. Callers use it to log the right thing: a missing
// pool on first start is information, a corrupt pool is a warning (FR-12.6 says
// never silently reset the pool).
func IsNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
