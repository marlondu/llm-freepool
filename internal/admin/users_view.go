package admin

import (
	"net/http"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
)

// Reading the account directory (FR-14.8). Both routes are CapViewUsers, which
// only administrators hold — an ordinary account is listed in nobody's view, not
// even its own, because "the user list" has no per-row meaning for somebody who
// may only see their own keys.
//
// Every field here is computed from the account store and the key store at read
// time. Nothing is cached or denormalised into the account file: a key count that
// had to be kept in step by hand would be wrong within a day, and the whole point
// of the page is to be believed.

// usageTotals is one day's traffic summed over a set of keys.
type usageTotals struct {
	// Day is the UTC day these counters cover, or "" when there has been no
	// traffic at all. It is reported because the counters reset at midnight UTC:
	// without it, a number that looks cumulative is not, and an operator reading
	// it as lifetime usage would draw the wrong conclusion.
	Day string `json:"day"`
	// Requests and Tokens cover the keys listed in this response only — for a
	// summary, that is every key the account owns.
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
	// Estimated is true when at least one of the contributing keys counted tokens
	// by byte size rather than from the reply's usage field, which happens for
	// streamed replies the gateway could not parse exactly (FR-10.4). It is
	// reported rather than hidden because an estimate and an exact count should
	// not be averaged into one number that claims to be both.
	Estimated bool `json:"estimated"`
}

// userSummary is one account as the admin API reports it.
//
// The key counts and the usage are derived, not stored: they answer "what does
// this person actually have and use", and keeping a copy on the account would mean
// two places to update for every key created or deleted.
type userSummary struct {
	ID       string         `json:"id"`
	Username string         `json:"username"`
	Role     account.Role   `json:"role"`
	Status   account.Status `json:"status"`
	// CreatedAt is when the account was made; LastLoginAt is nil for one that has
	// never logged in, which is a different thing from one that logged in long ago.
	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at"`
	// MustChangePassword is true for an account whose password was generated and
	// printed rather than chosen — it can only reach the password page until it is
	// replaced, so the console should say so next to the name.
	MustChangePassword bool `json:"must_change_password"`
	// KeyCount is every key the account owns; EnabledKeys is how many of those can
	// still authenticate. They are separate because "3 keys" reads very differently
	// from "3 keys" when all three were revoked last month.
	KeyCount     int         `json:"key_count"`
	EnabledKeys  int         `json:"enabled_key_count"`
	DisabledKeys int         `json:"disabled_key_count"`
	UsageToday   usageTotals `json:"usage_today"`
	// TotalRequests is not reported: the key store keeps one day of counters, and
	// the request trace is a seven-day ring rather than an aggregate. A "lifetime"
	// number here would be a guess. The trace is the honest source for history.
}

// userDetail is the summary plus the account's keys, which is what makes the page
// answer "which credential did this person create" — the question a directory
// cannot answer once an account is gone, and the reason delete refuses while keys
// remain (FR-14.9).
type userDetail struct {
	userSummary
	Keys []auth.KeyView `json:"keys"`
}

// handleUserList returns every account (FR-14.8).
func (s *Server) handleUserList(w http.ResponseWriter, r *http.Request) {
	summaries := make([]userSummary, 0, s.Accounts.Len())
	for _, u := range s.Accounts.List() {
		summaries = append(summaries, s.summarise(u.Username))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users":   summaries,
		"count":   len(summaries),
		"admins":  countRole(summaries, account.RoleAdmin),
		"enabled": countStatus(summaries, account.StatusActive),
	})
}

// handleUserGet returns one account with its keys.
func (s *Server) handleUserGet(w http.ResponseWriter, r *http.Request) {
	username, ok := s.userForPath(w, r)
	if !ok {
		return
	}
	detail := userDetail{userSummary: s.summarise(username), Keys: []auth.KeyView{}}
	if s.Keys != nil {
		// ListByOwner never returns system keys, so a system key cannot appear
		// under somebody's page. The console shows those in the key list instead.
		detail.Keys = s.Keys.ListByOwner(mustUserID(s.Accounts, username))
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": detail})
}

// summarise builds the list shape for one account.
func (s *Server) summarise(username string) userSummary {
	// Get only fails for an account that has just been deleted, which cannot
	// happen while this holds the read lock it was reached through; the zero value
	// is returned rather than panicking on a race that the directory does not allow.
	u, err := s.Accounts.Get(username)
	if err != nil {
		return userSummary{Username: username, Status: account.StatusDisabled}
	}
	out := userSummary{
		ID:                 u.ID,
		Username:           u.Username,
		Role:               u.Role,
		Status:             u.Status,
		CreatedAt:          u.CreatedAt,
		LastLoginAt:        u.LastLoginAt,
		MustChangePassword: u.MustChangePassword,
	}
	if s.Keys == nil {
		return out
	}
	owned := s.Keys.ListByOwner(u.ID)
	out.KeyCount = len(owned)
	for _, k := range owned {
		if k.Enabled {
			out.EnabledKeys++
		} else {
			out.DisabledKeys++
		}
		out.UsageToday.Requests += k.Usage.Requests
		out.UsageToday.Tokens += k.Usage.Tokens
		// The day is reported once, from the newest key that has any traffic. A key
		// with no traffic today carries an empty Day, so it does not overwrite the
		// day a busy key established.
		if k.Usage.Requests > 0 || k.Usage.Tokens > 0 {
			if k.Usage.Day > out.UsageToday.Day {
				out.UsageToday.Day = k.Usage.Day
			}
		}
		if k.Usage.Estimated {
			out.UsageToday.Estimated = true
		}
	}
	return out
}

func countRole(list []userSummary, role account.Role) int {
	n := 0
	for _, u := range list {
		if u.Role == role {
			n++
		}
	}
	return n
}

func countStatus(list []userSummary, status account.Status) int {
	n := 0
	for _, u := range list {
		if u.Status == status {
			n++
		}
	}
	return n
}
