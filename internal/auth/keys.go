// Package auth implements gateway API keys and admin sessions (FR-10).
//
// Client keys are shown once at creation and stored only as a SHA-256 hash, so
// a leaked state file does not hand out usable credentials (FR-10.1).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"llm-api-gateway/internal/ratelimit"
	"llm-api-gateway/internal/store"
)

// KeyPrefix marks gateway-issued keys.
const KeyPrefix = "gw-"

// Errors returned by Authenticate.
var (
	ErrUnknownKey    = errors.New("auth: unknown api key")
	ErrKeyDisabled   = errors.New("auth: api key is disabled")
	ErrKeyExpired    = errors.New("auth: api key has expired")
	ErrRateLimited   = errors.New("auth: api key request rate exceeded")
	ErrQuotaExceeded = errors.New("auth: api key daily token budget exceeded")
	ErrNotFound      = errors.New("auth: key not found")
)

// Usage is a key's traffic counters for one UTC day.
type Usage struct {
	Day      string `json:"day"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
	// Estimated marks days whose token count includes byte-based estimates
	// (streamed replies the gateway could not parse for exact usage).
	Estimated bool `json:"estimated,omitempty"`
}

// Key is one client credential.
type Key struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Prefix  string `json:"prefix"` // display hint only, never enough to use
	Hash    string `json:"hash"`   // sha256 hex of the secret
	Enabled bool   `json:"enabled"`

	// OwnerID is the account that created this key, or "" for a system key.
	//
	// Empty is the pre-account state, and it is deliberately what a key.json
	// written before accounts existed decodes to: the field is absent, so the
	// zero value applies and the key is system-level. That is the whole migration
	// (FR-14.7), and doing it this way is the point — assigning the existing keys
	// to the bootstrap administrator instead would hand one account ownership of
	// every credential in the deployment without anyone deciding to.
	//
	// A system key is visible and manageable by administrators only. It is never
	// visible to an ordinary account, so "no owner" cannot become a hiding place
	// for one account's keys.
	OwnerID string `json:"owner_id,omitempty"`

	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  time.Time  `json:"last_used_at,omitempty"`

	// ModelAllowlist restricts which models the key may use. Entries are exact
	// ids or "*" globs (for example "vendor/*:free"). Empty means "any model".
	ModelAllowlist []string `json:"model_allowlist,omitempty"`
	// RPM caps requests per minute for this key.
	RPM int `json:"rpm_limit,omitempty"`
	// DailyTokenCap caps tokens per UTC day. 0 disables the cap. The count is
	// exact when the gateway can read usage from the reply and estimated
	// otherwise.
	DailyTokenCap int `json:"daily_token_cap,omitempty"`

	Usage Usage `json:"usage"`

	bucket *ratelimit.Bucket
}

// KeyView is the redacted shape handed to the admin API and the console.
type KeyView struct {
	ID             string     `json:"id"`
	Label          string     `json:"label"`
	Prefix         string     `json:"prefix"`
	Enabled        bool       `json:"enabled"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	LastUsed       time.Time  `json:"last_used_at,omitempty"`
	ModelAllowlist []string   `json:"model_allowlist"`
	RPM            int        `json:"rpm_limit"`
	DailyTokenCap  int        `json:"daily_token_cap"`
	Usage          Usage      `json:"usage"`
	Revoked        bool       `json:"revoked"`
	// OwnerID is the owning account, or "" for a system key. It is always
	// emitted, including when empty, because the console has to be able to tell
	// "mine" from "nobody's" — omitting it would make the system keys invisible
	// as a category rather than merely unowned.
	OwnerID string `json:"owner_id"`
}

// View renders the key without its hash.
func (k Key) View() KeyView {
	return KeyView{
		ID: k.ID, Label: k.Label, Prefix: k.Prefix, Enabled: k.Enabled,
		CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt, LastUsed: k.LastUsed,
		ModelAllowlist: k.ModelAllowlist, RPM: k.RPM, DailyTokenCap: k.DailyTokenCap,
		Usage: k.Usage, Revoked: !k.Enabled, OwnerID: k.OwnerID,
	}
}

// OwnedBy reports whether this key belongs to the given account.
//
// A system key (no owner) belongs to nobody, which is what keeps it out of every
// ordinary account's view without needing a special case at each call site.
func (v KeyView) OwnedBy(userID string) bool {
	return userID != "" && v.OwnerID == userID
}

// Store holds every client key, persisted to disk.
type Store struct {
	mu   sync.RWMutex
	path string
	keys map[string]*Key
	rev  uint64
}

// keysData is the persisted shape.
type keysData struct {
	SchemaVersion int       `json:"schema_version"`
	SavedAt       time.Time `json:"saved_at"`
	Keys          []Key     `json:"keys"`
}

// NewStore returns a store backed by path (empty path disables persistence).
func NewStore(path string) *Store {
	return &Store{path: path, keys: map[string]*Key{}}
}

// Revision increments on every mutation, so callers can persist only on change.
func (s *Store) Revision() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rev
}

// Load reads the keys file, tolerating a missing one on first run.
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	var data keysData
	err := store.Load(s.path, &data)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range data.Keys {
		k := data.Keys[i]
		k.bucket = ratelimit.New(k.RPM)
		s.keys[k.ID] = &k
	}
	return nil
}

// Save writes the keys file atomically.
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	return store.Save(s.path, s.snapshot(), store.DefaultBackups)
}

func (s *Store) snapshot() keysData {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Key, 0, len(s.keys))
	for _, k := range s.keys {
		cp := *k
		cp.bucket = nil // runtime-only
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return keysData{SchemaVersion: 1, SavedAt: time.Now().UTC(), Keys: out}
}

// CreateOptions configures a new key.
type CreateOptions struct {
	Label          string
	ModelAllowlist []string
	RPM            int
	DailyTokenCap  int
	TTL            time.Duration
	// OwnerID is the account the key is created for. Empty means a system key,
	// which only administrators can see or manage.
	//
	// There is deliberately no way for the caller to name somebody else's account
	// from here: the admin API sets this to the authenticated caller's own id, and
	// the CLI leaves it empty. Minting a credential *for* another account is a
	// decision that belongs to a future, explicit feature (T12), not a side effect
	// of a label field.
	OwnerID string
}

// GenerateSecret returns a high-entropy token, used for the admin bootstrap.
func GenerateSecret() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("auth: generate secret: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// Create mints a key and returns its secret exactly once.
func (s *Store) Create(opts CreateOptions) (secret string, view KeyView, err error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", KeyView{}, fmt.Errorf("auth: generate key: %w", err)
	}
	secret = KeyPrefix + hex.EncodeToString(raw)

	key := &Key{
		ID:             "key_" + hex.EncodeToString(raw[:6]),
		Label:          opts.Label,
		Prefix:         secret[:len(KeyPrefix)+6],
		Hash:           hashSecret(secret),
		Enabled:        true,
		OwnerID:        opts.OwnerID,
		CreatedAt:      time.Now().UTC(),
		ModelAllowlist: opts.ModelAllowlist,
		RPM:            opts.RPM,
		DailyTokenCap:  opts.DailyTokenCap,
		bucket:         ratelimit.New(opts.RPM),
	}
	if opts.TTL > 0 {
		expires := key.CreatedAt.Add(opts.TTL)
		key.ExpiresAt = &expires
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[key.ID] = key
	s.rev++
	return secret, key.View(), nil
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// List returns redacted keys, newest first.
func (s *Store) List() []KeyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listLocked(func(KeyView) bool { return true })
}

// ListByOwner returns the keys belonging to one account, newest first.
//
// System keys are never included, for the same reason KeyView.OwnedBy excludes
// them: "no owner" is not a wildcard. An account id is never empty in practice, so
// the empty case cannot accidentally return the whole store — and it is written
// that way deliberately rather than trusting the caller.
func (s *Store) ListByOwner(ownerID string) []KeyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if ownerID == "" {
		return nil
	}
	return s.listLocked(func(v KeyView) bool { return v.OwnedBy(ownerID) })
}

// listLocked renders and orders the keys that match. The caller holds the lock.
func (s *Store) listLocked(keep func(KeyView) bool) []KeyView {
	out := make([]KeyView, 0, len(s.keys))
	for _, k := range s.keys {
		v := k.View()
		if keep(v) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// OwnerOf reports which account a key belongs to. The boolean is false when the
// key does not exist.
//
// It exists so the admin layer can answer "may this caller touch that key" without
// rendering a whole view, and so the request trace can map a recorded key id back
// to an owner after the fact.
func (s *Store) OwnerOf(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.keys[id]
	if !ok {
		return "", false
	}
	return k.OwnerID, true
}

// Get returns one redacted key.
func (s *Store) Get(id string) (KeyView, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.keys[id]
	if !ok {
		return KeyView{}, false
	}
	return k.View(), true
}

// Update mutates a key under lock. It is how the admin API edits limits.
func (s *Store) Update(id string, mutate func(*Key) error) (KeyView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[id]
	if !ok {
		return KeyView{}, ErrNotFound
	}
	if err := mutate(k); err != nil {
		return KeyView{}, err
	}
	k.bucket = ratelimit.New(k.RPM)
	s.rev++
	return k.View(), nil
}

// Revoke disables a key without deleting its history.
// Revoke disables a key without removing it.
//
// Revoke is the reversible action: the record, and the usage history attached to
// it, stay for the audit trail. Delete is what an operator reaches for when the
// key was a mistake or a throwaway and its history is noise.
func (s *Store) Revoke(id string) error {
	_, err := s.Update(id, func(k *Key) error {
		k.Enabled = false
		return nil
	})
	return err
}

// Delete removes a key entirely, including its usage counters.
//
// Why a hard delete exists at all: a deployment accumulates throwaway keys
// during setup and verification, and a console listing every one of them — mostly
// disabled, mostly never used — is worse than useless, because the operator has
// to work out which one is live. Revoke cannot solve that, by design: it keeps
// the record on purpose.
//
// The cost is stated plainly: the usage history goes with the key. For a
// credential that was mis-issued and rotated that is the desired outcome; for a
// key that carried real traffic, prefer Revoke and read the usage off
// `keys -action list` first.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[id]; !ok {
		return fmt.Errorf("auth: unknown key %q", id)
	}
	delete(s.keys, id)
	s.rev++
	return nil
}

// Len reports how many keys exist.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.keys)
}

// ReplaceFrom swaps the in-memory keys for another store's contents.
//
// The running server uses it to pick up keys created by the CLI or edited by
// hand without a restart.
func (s *Store) ReplaceFrom(other *Store) {
	if other == nil {
		return
	}
	other.mu.RLock()
	fresh := make(map[string]*Key, len(other.keys))
	for id, k := range other.keys {
		cp := *k
		cp.bucket = ratelimit.New(cp.RPM)
		fresh[id] = &cp
	}
	other.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = fresh
	s.rev++
}

// Authenticate verifies a presented secret and returns the key.
func (s *Store) Authenticate(secret string) (*Key, error) {
	if !strings.HasPrefix(secret, KeyPrefix) {
		return nil, ErrUnknownKey
	}
	want := hashSecret(secret)

	s.mu.RLock()
	var found *Key
	for _, k := range s.keys {
		if subtle.ConstantTimeCompare([]byte(k.Hash), []byte(want)) == 1 {
			found = k
			break
		}
	}
	s.mu.RUnlock()

	if found == nil {
		return nil, ErrUnknownKey
	}
	if !found.Enabled {
		return nil, ErrKeyDisabled
	}
	if found.ExpiresAt != nil && time.Now().After(*found.ExpiresAt) {
		return nil, ErrKeyExpired
	}
	return found, nil
}

// Limit checks the per-key rate limit without blocking, and records the use.
func (s *Store) Limit(k *Key) error {
	if k == nil || k.bucket == nil {
		return nil
	}
	if !k.bucket.TryAcquire() {
		return ErrRateLimited
	}
	return nil
}

// OverQuota reports whether the key has exhausted its daily token budget.
func (s *Store) OverQuota(k *Key, now time.Time) bool {
	if k == nil || k.DailyTokenCap <= 0 {
		return false
	}
	if k.Usage.Day != utcDay(now) {
		return false // counters reset with the day
	}
	return k.Usage.Tokens >= int64(k.DailyTokenCap)
}

// Charge records one request and its token cost against the key.
func (s *Store) Charge(id string, tokens int64, estimated bool, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[id]
	if !ok {
		return
	}
	day := utcDay(now)
	if k.Usage.Day != day {
		k.Usage = Usage{Day: day}
	}
	k.Usage.Requests++
	k.Usage.Tokens += tokens
	k.Usage.Estimated = k.Usage.Estimated || estimated
	k.LastUsed = now
	s.rev++
}

// Allows reports whether the key may use a model id.
func (k *Key) Allows(modelID string) bool {
	if len(k.ModelAllowlist) == 0 {
		return true
	}
	for _, pattern := range k.ModelAllowlist {
		if MatchPattern(pattern, modelID) {
			return true
		}
	}
	return false
}

// MatchPattern matches a model id against a pattern with "*" wildcards.
func MatchPattern(pattern, value string) bool {
	if pattern == "" {
		return false
	}
	if pattern == "*" || pattern == value {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}
	parts := strings.Split(pattern, "*")
	pos := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		idx := strings.Index(value[pos:], part)
		if idx < 0 {
			return false
		}
		if i == 0 && idx != 0 {
			return false
		}
		pos += idx + len(part)
	}
	// A trailing non-wildcard part must anchor at the end.
	if last := parts[len(parts)-1]; last != "" && !strings.HasSuffix(value, last) {
		return false
	}
	return true
}

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// DefaultPath is where the keys file lives inside a state directory.
func DefaultPath(stateDir string) string {
	return filepath.Join(stateDir, "keys.json")
}

// Path returns the file the store persists to, for diagnostics.
func (s *Store) Path() string { return s.path }

// EnsureDir creates the state directory with restrictive permissions.
func EnsureDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

// authenticateByID is a test helper: it recovers the key object for a known id
// without needing the plaintext secret.
func (s *Store) authenticateByID(id string) (*Key, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.keys[id]
	if !ok {
		return nil, ErrNotFound
	}
	return k, nil
}
