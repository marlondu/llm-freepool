package admin

import (
	"errors"
	"fmt"
	"net/http"

	"llm-api-gateway/internal/account"
)

// User management (FR-14.9). Every route here is CapManageUser, which only
// administrators hold; there is no self-service equivalent, because an account
// changing its own role or status is exactly the escalation these routes exist to
// prevent.
//
// Two rules run through all of them:
//
//   - The account directory is the authority on what may not happen (the last
//     administrator cannot be demoted, disabled or deleted), and this layer maps
//     those refusals onto status codes. It does not re-implement the rule, because
//     two copies of "is this the last admin" would eventually disagree.
//   - Every mutation is persisted before the response is written. T9 shipped a bug
//     where a password change was acknowledged and lost on the next restart, and
//     the fix is to not write the response first.

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.Username == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "username is required")
		return
	}
	role := account.Role(req.Role)
	if role == "" {
		role = account.RoleUser
	}
	if !role.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_role",
			fmt.Sprintf("role must be %q or %q", account.RoleAdmin, account.RoleUser))
		return
	}

	// An omitted password is generated, and the account is then required to replace
	// it. This mirrors the bootstrap (FR-14.3) and key creation: a secret that was
	// printed into somebody's terminal rather than chosen by a person must not stay
	// valid, and there is no second chance to collect it.
	generated := req.Password == ""
	password := req.Password
	if generated {
		var err error
		if password, err = account.GeneratePassword(); err != nil {
			writeError(w, http.StatusInternalServerError, "generate_failed", err.Error())
			return
		}
	}

	user, err := s.Accounts.Create(account.CreateOptions{
		Username: req.Username, Password: password, Role: role,
	})
	switch {
	case errors.Is(err, account.ErrExists):
		writeError(w, http.StatusConflict, "username_taken", "that username is already in use")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "create_failed", err.Error())
		return
	}
	if generated {
		if err := s.Accounts.SetMustChangePassword(user.Username, true); err != nil {
			writeError(w, http.StatusInternalServerError, "create_failed", err.Error())
			return
		}
	}
	if err := s.Accounts.Save(); err != nil {
		s.logger().Error("failed to persist accounts", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed",
			"the account was created but could not be persisted; retry or restart")
		return
	}
	view, err := s.userView(user.Username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}
	body := map[string]any{"user": view}
	if generated {
		// Returned exactly once, like a key secret. It is never persisted in
		// plaintext, so a lost response means resetting the password, not reading
		// it out of a file.
		body["password"] = password
		body["must_change_password"] = true
	}
	s.logger().Info("account created", "username", user.Username, "role", user.Role,
		"generated_password", generated)
	writeJSON(w, http.StatusCreated, body)
}

// handleUserUpdate changes an account's role and/or status.
func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Role   *string `json:"role"`
		Status *string `json:"status"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	username, ok := s.userForPath(w, r)
	if !ok {
		return
	}
	if req.Role == nil && req.Status == nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"nothing to change: send role and/or status")
		return
	}

	// Both changes go through the directory, which is what refuses the ones that
	// would lock everybody out. A caller that wanted to demote the last
	// administrator gets the same answer whichever field it used.
	if req.Role != nil {
		role := account.Role(*req.Role)
		if !role.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_role",
				fmt.Sprintf("role must be %q or %q", account.RoleAdmin, account.RoleUser))
			return
		}
		if err := s.Accounts.SetRole(username, role); err != nil {
			s.writeAccountError(w, "change role", err)
			return
		}
	}
	if req.Status != nil {
		status := account.Status(*req.Status)
		if !status.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_status",
				`status must be "active" or "disabled"`)
			return
		}
		if err := s.Accounts.SetStatus(username, status); err != nil {
			s.writeAccountError(w, "change status", err)
			return
		}
	}
	if err := s.Accounts.Save(); err != nil {
		s.logger().Error("failed to persist accounts", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed",
			"the change was applied but could not be persisted; retry or restart")
		return
	}
	s.logger().Info("account updated", "username", username)
	view, err := s.userView(username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": view})
}

// handleUserPassword resets an account's password on an administrator's
// instruction.
//
// There is deliberately no "show me the current password" and no way to set one
// without replacing it: the directory stores PBKDF2 hashes, and the only copy of a
// password that ever exists is what the account holder typed (FR-14.2).
func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	username, ok := s.userForPath(w, r)
	if !ok {
		return
	}

	generated := req.Password == ""
	password := req.Password
	if generated {
		var err error
		if password, err = account.GeneratePassword(); err != nil {
			writeError(w, http.StatusInternalServerError, "generate_failed", err.Error())
			return
		}
	}
	if err := s.Accounts.SetPassword(username, password); err != nil {
		s.writeAccountError(w, "reset password", err)
		return
	}
	if generated {
		// Same reasoning as creation: a password the account holder never chose has
		// to be replaced by one they did.
		if err := s.Accounts.SetMustChangePassword(username, true); err != nil {
			s.writeAccountError(w, "reset password", err)
			return
		}
	}
	if err := s.Accounts.Save(); err != nil {
		s.logger().Error("failed to persist accounts", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed",
			"the password was changed but could not be persisted; retry or restart")
		return
	}
	s.logger().Info("account password reset", "username", username,
		"generated", generated, "sessions_invalidated", true)
	body := map[string]any{"ok": true, "sessions_invalidated": true}
	if generated {
		body["password"] = password
		body["must_change_password"] = true
	}
	writeJSON(w, http.StatusOK, body)
}

// handleUserDelete removes an account.
//
// It refuses while the account still owns client keys. The alternative is worse
// than refusing: the keys would keep an owner id that resolves to nobody, so they
// would vanish from their creator's console while still working, and no account
// would be able to revoke them. An operator who really wants them gone deletes
// them first, and the error says how many there are.
func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	username, ok := s.userForPath(w, r)
	if !ok {
		return
	}
	if s.Keys != nil {
		if owned := s.Keys.ListByOwner(mustUserID(s.Accounts, username)); len(owned) > 0 {
			writeError(w, http.StatusConflict, "owns_keys",
				fmt.Sprintf("this account still owns %d client key(s); delete or reassign them first",
					len(owned)))
			return
		}
	}
	if err := s.Accounts.Delete(username); err != nil {
		s.writeAccountError(w, "delete", err)
		return
	}
	if err := s.Accounts.Save(); err != nil {
		s.logger().Error("failed to persist accounts", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed",
			"the account was removed but could not be persisted; retry or restart")
		return
	}
	s.logger().Info("account deleted", "username", username)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- helpers ---

// userForPath resolves the {id} path value to a username, answering 404 when there
// is no such account.
//
// The admin API addresses accounts by id, like every other resource here, because
// the id is the stable handle that key ownership and audit records already
// reference. The directory's mutating methods are keyed by username, so this is the
// one place the two are bridged.
func (s *Server) userForPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	user, err := s.Accounts.GetByID(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown_user", "no such account")
		return "", false
	}
	return user.Username, true
}

func mustUserID(store *account.Store, username string) string {
	user, err := store.Get(username)
	if err != nil {
		return ""
	}
	return user.ID
}

// writeAccountError maps a directory refusal onto a status code.
//
// The distinction the console needs is "you may not do that" (409, retrying will
// not help) versus "that does not exist" (404). ErrLastAdmin is the important one:
// it is a conflict with the current state of the deployment, not a bad request, and
// answering 400 would suggest the request was malformed.
func (s *Server) writeAccountError(w http.ResponseWriter, action string, err error) {
	switch {
	case errors.Is(err, account.ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown_user", "no such account")
	case errors.Is(err, account.ErrLastAdmin):
		writeError(w, http.StatusConflict, "last_admin",
			"refusing to "+action+": this is the last active administrator, "+
				"and a directory with no administrator can only be repaired from the server")
	case errors.Is(err, account.ErrExists):
		writeError(w, http.StatusConflict, "username_taken", "that username is already in use")
	default:
		writeError(w, http.StatusBadRequest, "rejected", err.Error())
	}
}

// userView renders one account for the admin API.
//
// It is the same shape the account list uses (T13), built here so the create and
// update responses cannot drift from what a list would report about the same
// account — a create response that says less than the list is how an operator ends
// up not trusting the list.
func (s *Server) userView(username string) (map[string]any, error) {
	user, err := s.Accounts.Get(username)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"id":                   user.ID,
		"username":             user.Username,
		"role":                 user.Role,
		"status":               user.Status,
		"created_at":           user.CreatedAt,
		"must_change_password": user.MustChangePassword,
	}
	if user.LastLoginAt != nil {
		out["last_login_at"] = *user.LastLoginAt
	} else {
		out["last_login_at"] = nil
	}
	return out, nil
}
