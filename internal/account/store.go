package account

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"llm-api-gateway/internal/store"
)

// FileName is the user directory inside the state directory.
const FileName = "users.json"

// Role is the two-valued role set (FR-14.1). More roles have no current
// requirement behind them; the requirement to note is that a future capability
// should be a bit on `user`, not a third role.
type Role string

// The roles.
const (
	RoleAdmin Role = "admin"
	RoleUser  Role = "user"
)

// Valid reports whether r is one of the two roles.
func (r Role) Valid() bool { return r == RoleAdmin || r == RoleUser }

// Status is an account's lifecycle state.
//
// Disabled rather than deleted: FR-14.9 forbids deleting the last admin, and
// disabling keeps the audit trail attributable. A user removed from the gateway
// while their keys still exist would leave those keys unowned in the log.
type Status string

// The statuses.
const (
	StatusActive   Status = "active"
	StatusDisabled Status = "disabled"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool { return s == StatusActive || s == StatusDisabled }

// User is one account (FR-14.1).
//
// PasswordHash is the only secret-bearing field, and it holds a PBKDF2 digest, not
// a password. There is deliberately no field that could hold a plaintext password:
// grepping users.json for one has to be able to come up empty, and a struct that
// never had the field makes that a property of the type rather than of the code
// that fills it in.
type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Role     Role   `json:"role"`
	Status   Status `json:"status"`

	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`

	// PasswordHash is `pbkdf2-sha256$<iterations>$<salt>$<hash>`.
	PasswordHash string `json:"password_hash"`
}

// Active reports whether the account may authenticate.
func (u User) Active() bool { return u.Status == StatusActive }

// Display is the human label used in logs and the admin view.
func (u User) Display() string { return u.Username + " (" + string(u.Role) + ")" }

// View is a User without the password hash, for any response body.
//
// Every API path returns this rather than a User. A view type is used instead of
// deleting the field at the call site because a field that must always be removed
// is a field that eventually is not.
type View struct {
	ID          string     `json:"id"`
	Username    string     `json:"username"`
	Role        Role       `json:"role"`
	Status      Status     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
}

// View strips the password hash.
func (u User) View() View {
	return View{
		ID: u.ID, Username: u.Username, Role: u.Role, Status: u.Status,
		CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt,
	}
}

// fileData is the on-disk shape of users.json.
type fileData struct {
	SchemaVersion int       `json:"schema_version"`
	SavedAt       time.Time `json:"saved_at"`
	Users         []*User   `json:"users"`
}

// Store is the user directory. It is safe for concurrent use.
type Store struct {
	mu    sync.RWMutex
	path  string
	users map[string]*User // by username
}

// Errors the store returns.
var (
	// ErrNotFound means no such username.
	ErrNotFound = errors.New("account: no such user")
	// ErrExists means the username is taken.
	ErrExists = errors.New("account: username already exists")
	// ErrUsernameInvalid means the username failed validation.
	ErrUsernameInvalid = errors.New("account: username must be 1-32 characters of letters, digits, dot, dash or underscore")
	// ErrLastAdmin means the change would leave no administrator (FR-14.9).
	ErrLastAdmin = errors.New("account: refusing to remove the last administrator")
)

// New returns a store backed by path. An empty path yields an in-memory store,
// which is what tests and any caller that only needs verification use.
func New(path string) *Store {
	return &Store{path: path, users: map[string]*User{}}
}

// DefaultPath is where the directory lives in a normal state directory.
func DefaultPath(stateDir string) string { return stateDir + "/" + FileName }

// Load reads users.json.
//
// A missing file is not an error: the first run has no accounts yet, and the
// caller decides what to do about that (T7 bootstraps the first admin). A corrupt
// file IS an error and is not papered over from a backup: a rolled-back user
// directory would silently re-grant an admin role to a demoted account, so the
// caller must deal with it — the same reasoning that makes the key file fatal.
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	var data fileData
	err := store.Load(s.path, &data)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		// Note the difference from the key store deliberately: no backup
		// recovery here. A backup of users.json is a backup of a set of *roles*.
		return fmt.Errorf("account: read %s: %w", FileName, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.users = make(map[string]*User, len(data.Users))
	for _, u := range data.Users {
		if u == nil || u.Username == "" {
			continue
		}
		// A file written by hand, or by an older build, may be missing fields.
		// Filling them in here means every reader downstream can assume them.
		if !u.Role.Valid() {
			u.Role = RoleUser
		}
		if !u.Status.Valid() {
			u.Status = StatusActive
		}
		cp := *u
		s.users[strings.ToLower(u.Username)] = &cp
	}
	return nil
}

// Save writes users.json with the same atomicity and backups as every other state
// file.
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	return store.Save(s.path, s.snapshot(), store.DefaultBackups)
}

func (s *Store) snapshot() fileData {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data := fileData{SchemaVersion: 1, SavedAt: time.Now().UTC(), Users: make([]*User, 0, len(s.users))}
	// Sorted by username so the file is stable: a store that rewrites its users in
	// map order produces a diff every save, which makes a real change invisible.
	for _, u := range s.byUsernameLocked() {
		cp := *u
		data.Users = append(data.Users, &cp)
	}
	return data
}

func (s *Store) byUsernameLocked() []*User {
	out := make([]*User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

// CreateOptions describes a new account.
type CreateOptions struct {
	Username string
	Password string
	Role     Role
}

// Create adds an account.
//
// The password is hashed here and never stored: the options struct holding it
// goes out of scope, and no field anywhere holds the plaintext. The generated
// password is not returned, because a caller that wanted one would have to be
// storing it.
func (s *Store) Create(opts CreateOptions) (User, error) {
	username, err := NormaliseUsername(opts.Username)
	if err != nil {
		return User{}, err
	}
	if opts.Role == "" {
		opts.Role = RoleUser
	}
	if !opts.Role.Valid() {
		return User{}, fmt.Errorf("account: unknown role %q", opts.Role)
	}
	hash, err := HashPassword(opts.Password)
	if err != nil {
		return User{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.users[username]; exists {
		return User{}, ErrExists
	}
	now := time.Now().UTC()
	u := &User{
		// The id is derived from the username rather than random: it is a stable
		// public handle (key ownership and audit records reference it), and two
		// accounts must not be able to collide on it.
		ID:           userID(username),
		Username:     username,
		Role:         opts.Role,
		Status:       StatusActive,
		CreatedAt:    now,
		PasswordHash: hash,
	}
	s.users[username] = u
	return *u, nil
}

// Get returns an account by username.
func (s *Store) Get(username string) (User, error) {
	username, err := NormaliseUsername(username)
	if err != nil {
		return User{}, ErrNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, ok := s.users[username]
	if !ok {
		return User{}, ErrNotFound
	}
	return *u, nil
}

// GetByID returns an account by its id.
func (s *Store) GetByID(id string) (User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users {
		if u.ID == id {
			return *u, nil
		}
	}
	return User{}, ErrNotFound
}

// Verify checks a username and password.
//
// It returns the same error for an unknown user, a disabled account and a wrong
// password (FR-14.4), and it always performs a hash computation, because returning
// early on an unknown username would make the endpoint a username oracle by
// timing alone. The dummy verification is what keeps that cost constant.
func (s *Store) Verify(username, password string) (User, error) {
	key, err := NormaliseUsername(username)
	if err != nil {
		// Still spend the hash cost, so a malformed username is not faster.
		_ = VerifyPassword(dummyHash, password)
		return User{}, ErrInvalidCredentials
	}

	s.mu.RLock()
	u, ok := s.users[key]
	if ok {
		cp := *u
		s.mu.RUnlock()
		if !cp.Active() {
			// A disabled account still pays for verification, and reports the same
			// error: "your password is wrong" would tell an attacker which
			// usernames exist.
			_ = VerifyPassword(dummyHash, password)
			return User{}, ErrInvalidCredentials
		}
		if ok := VerifyPassword(cp.PasswordHash, password); !ok {
			return User{}, ErrInvalidCredentials
		}
		return cp, nil
	}
	s.mu.RUnlock()

	_ = VerifyPassword(dummyHash, password)
	return User{}, ErrInvalidCredentials
}

// ErrInvalidCredentials is the one error every failed login returns.
var ErrInvalidCredentials = errors.New("account: invalid credentials")

// dummyHash is a real PBKDF2 hash of a value nobody knows, used to spend the same
// CPU on an unknown username that a real verification costs. It is computed once at
// init rather than per call: the point is the cost, not the result.
var dummyHash = func() string {
	hash, err := HashPassword("dummy-password-for-constant-cost")
	if err != nil {
		// Cannot happen: the literal satisfies the policy by length and is not in
		// the weak list. If it ever did fail, an empty hash makes every
		// verification of an unknown user fast, which is the thing this prevents.
		return ""
	}
	return hash
}()

// MarkLogin records a successful login (FR-14.8 wants the last login time).
func (s *Store) MarkLogin(username string) error {
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	u.LastLoginAt = &now
	return nil
}

// SetPassword replaces an account's password.
func (s *Store) SetPassword(username, password string) error {
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	u.PasswordHash = hash
	return nil
}

// SetStatus enables or disables an account.
//
// Disabling the last administrator is refused (FR-14.9): a directory with no admin
// can only be repaired from the server console, and "I disabled myself" is not a
// state anyone should be able to reach by accident.
func (s *Store) SetStatus(username string, status Status) error {
	if !status.Valid() {
		return fmt.Errorf("account: unknown status %q", status)
	}
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	if status == StatusDisabled && u.Role == RoleAdmin && s.activeAdminsLocked() <= 1 {
		return ErrLastAdmin
	}
	u.Status = status
	return nil
}

// SetRole changes an account's role.
//
// Demoting the last administrator is refused, for the same reason as disabling one.
func (s *Store) SetRole(username string, role Role) error {
	if !role.Valid() {
		return fmt.Errorf("account: unknown role %q", role)
	}
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	if u.Role == RoleAdmin && role == RoleUser && s.activeAdminsLocked() <= 1 {
		return ErrLastAdmin
	}
	u.Role = role
	return nil
}

// Delete removes an account. Refused for the last administrator (FR-14.9).
//
// Deleting is a separate operation from disabling on purpose: a directory that can
// forget an account cannot answer "which key did this person create", and the
// audit trail refers to user ids.
func (s *Store) Delete(username string) error {
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	if u.Role == RoleAdmin && s.activeAdminsLocked() <= 1 {
		return ErrLastAdmin
	}
	delete(s.users, key)
	return nil
}

func (s *Store) activeAdminsLocked() int {
	n := 0
	for _, u := range s.users {
		if u.Role == RoleAdmin && u.Active() {
			n++
		}
	}
	return n
}

// List returns every account, sorted by username.
func (s *Store) List() []View {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]View, 0, len(s.users))
	for _, u := range s.byUsernameLocked() {
		out = append(out, u.View())
	}
	return out
}

// Len reports how many accounts exist.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.users)
}

// HasAdmin reports whether any active administrator exists, which is what T7's
// bootstrap checks to decide whether to mint the first one.
func (s *Store) HasAdmin() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeAdminsLocked() > 0
}

// Rehash upgrades a stored hash when the policy has moved on, so raising the
// iteration count later does not leave old accounts weak forever.
func (s *Store) Rehash(username, password string) error {
	key, err := NormaliseUsername(username)
	if err != nil {
		return ErrNotFound
	}
	fresh, err := HashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[key]
	if !ok {
		return ErrNotFound
	}
	u.PasswordHash = fresh
	return nil
}

// NormaliseUsername validates and canonicalises a username.
//
// Lower-casing is what makes "Admin" and "admin" the same account, which is the
// behaviour an operator expects and the one that stops two spellings of the same
// name from holding different roles.
func NormaliseUsername(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" || len(name) > 32 {
		return "", ErrUsernameInvalid
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return "", ErrUsernameInvalid
		}
	}
	return name, nil
}

// userID derives a stable id from a username.
func userID(username string) string {
	sum := sha256.Sum256([]byte("account:" + username))
	return "usr_" + hex.EncodeToString(sum[:6])
}
