package account

import (
	"errors"
	"time"
)

// BootstrapUsername is the account name the first administrator gets. It is a
// constant rather than a flag because "root" is what an operator will type without
// reading the log, and because a predictable name is not a security problem here:
// the password is 24 random characters.
const BootstrapUsername = "root"

// Bootstrap is the result of minting the first administrator.
type Bootstrap struct {
	// User is the account that was created.
	User User
	// Password is the generated password. It exists exactly long enough to be
	// logged once, and is never persisted — only its PBKDF2 hash is.
	Password string
	// Created reports whether an account was created. False means the directory
	// already had an administrator and nothing was done.
	Created bool
}

// BootstrapResult mints the first administrator if the directory has no active one
// (FR-14.3).
//
// The password is generated, never chosen, and never stored in plaintext: the log
// line is the only copy, which is what makes "printed once" a property of the
// design rather than a promise. A restart cannot reprint it, because there is
// nothing to reprint — only a hash.
//
// It refuses the documented default. `root/root` would be a real credential
// published in this repository, and a deployment that took it would look
// configured while being open; the requirement asks for it to be an explicit
// opt-in, and it is not one (D10).
func (s *Store) Bootstrap() (Bootstrap, error) {
	if s.HasAdmin() {
		return Bootstrap{}, nil
	}
	password, err := GeneratePassword()
	if err != nil {
		return Bootstrap{}, err
	}
	u, err := s.Create(CreateOptions{
		Username: BootstrapUsername,
		Password: password,
		Role:     RoleAdmin,
	})
	if err != nil {
		return Bootstrap{}, err
	}
	// The password was printed to a log, not chosen by a person, so the account
	// starts unable to do anything except choose one.
	if err := s.SetMustChangePassword(BootstrapUsername, true); err != nil {
		return Bootstrap{}, err
	}
	u, err = s.Get(BootstrapUsername)
	if err != nil {
		return Bootstrap{}, err
	}
	return Bootstrap{User: u, Password: password, Created: true}, nil
}

// SetMustChangePassword sets or clears the forced-change flag.
func (s *Store) SetMustChangePassword(username string, required bool) error {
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
	u.MustChangePassword = required
	s.markDirty()
	return nil
}

// ErrBootstrapRefused is returned when a caller asks for a default-password
// administrator. The requirement calls for `root/root` to be an explicit opt-in
// (FR-14.3), and this build does not provide that opt-in, so the honest answer is
// to refuse rather than to ship a well-known credential.
var ErrBootstrapRefused = errors.New("account: the default root/root credential is not available; use the generated password")

// CheckDefaultPassword exists so the refusal above is testable and so a future
// build that does add the opt-in has one place to change.
func CheckDefaultPassword(username, password string) error {
	if username == BootstrapUsername && password == "root" {
		return ErrBootstrapRefused
	}
	return nil
}

// AccountAge is how long an account has existed, for the admin view.
func (u User) AccountAge(now time.Time) time.Duration {
	if u.CreatedAt.IsZero() {
		return 0
	}
	return now.Sub(u.CreatedAt)
}
