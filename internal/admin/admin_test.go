package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/auth"
)

func TestLoginLogoutSession(t *testing.T) {
	s := newTestStore(t)
	secret, view, err := s.Create(CreateOptions{Label: "demo"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	store := auth.NewStore(auth.DefaultPath(""))
	_ = store.Load()
	store.Update(view.ID, func(k *auth.Key) error { k.Enabled = true; return nil })
	admin := NewAdminAuth(secret)

	// Login produces a signed cookie.
	h := admin.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"token":"`+secret+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(CSRFHeader, "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d (%s)", rec.Code, rec.Body.String())
	}

	// Read status with the cookie (no token header needed for session-based).
	req2 := httptest.NewRequest(http.MethodGet, "/admin/api/status", nil)
	cookie := rec.Result().Cookies()
	for _, c := range cookie {
		req2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("session request = %d (%s)", rec2.Code, rec2.Body.String())
	}

	// Logout clears the cookie.
	req3 := httptest.NewRequest(http.MethodPost, "/admin/api/logout", nil)
	for _, c := range cookie {
		req3.AddCookie(c)
	}
	req3.Header.Set(CSRFHeader, "1")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("logout = %d (%s)", rec3.Code, rec3.Body.String())
	}
}

func newTestStore(t *testing.T) *auth.Store {
	t.Helper()
	s := auth.NewStore("")
	_ = s.Load()
	return s
}
