package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
)

// modelsResponse is the shape handleModelsList returns. Only the fields these
// tests assert on are declared; encoding/json ignores the rest.
type modelsResponse struct {
	Models []struct {
		ID      string `json:"id"`
		ModelID string `json:"model_id"`
		State   string `json:"state"`
	} `json:"models"`
	Count    int            `json:"count"`
	Total    int            `json:"total"`
	Limit    int            `json:"limit"`
	Offset   int            `json:"offset"`
	PoolSize int            `json:"pool_size"`
	ByState  map[string]int `json:"by_state"`
}

func modelIDs(r modelsResponse) []string {
	out := make([]string, len(r.Models))
	for i, m := range r.Models {
		out[i] = m.ModelID
	}
	return out
}

func joinIDs(ids []string) string {
	out := ""
	for i, id := range ids {
		if i > 0 {
			out += ","
		}
		out += id
	}
	return out
}

// adminPool is a fixed, deliberately uneven pool: three states, one priced
// model, one never-measured model, and creation times that do not follow the
// naming order, so a query that accidentally relies on map iteration order fails
// instead of passing by luck.
func adminPool() *pool.Pool {
	p := pool.New()
	mk := func(id string, created int64, st pool.State, free bool) {
		p.Upsert(pool.Entry{
			ID: "src::" + id, Source: pool.Source{ID: "src"}, ModelID: id,
			DisplayName: id, IsFree: free, Created: created, State: st,
		})
	}
	mk("alpha", 3000, pool.StateAvailable, true)
	mk("bravo", 1000, pool.StateAvailable, true)
	mk("charlie", 2000, pool.StateDegraded, true)
	mk("delta", 4000, pool.StateDegraded, false)
	mk("echo", 5000, pool.StateQuarantined, true)
	return p
}

func getModels(t *testing.T, s *Server, query string) modelsResponse {
	t.Helper()
	h := s.Routes(auth.NewAdminAuth("test-admin-token"))
	req := httptest.NewRequest(http.MethodGet, "/admin/api/models"+query, nil)
	req.Header.Set("Authorization", "Bearer test-admin-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200 (body %s)", query, rec.Code, rec.Body.String())
	}
	var out modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", query, err)
	}
	return out
}

func newModelsServer() *Server {
	return &Server{Pool: adminPool()}
}

// TestModelsListPagingParameters is the T4 acceptance surface: limit and offset
// page the list, and total reports the unpaged match count so a console can tell
// "50 of 2000" from "the end".
func TestModelsListPagingParameters(t *testing.T) {
	s := newModelsServer()

	all := getModels(t, s, "")
	if all.Total != 5 || all.Count != 5 {
		t.Fatalf("no params: total=%d count=%d, want 5/5", all.Total, all.Count)
	}
	if all.PoolSize != 5 {
		t.Errorf("pool_size = %d, want 5", all.PoolSize)
	}

	page1 := getModels(t, s, "?limit=2&offset=0")
	page2 := getModels(t, s, "?limit=2&offset=2")
	last := getModels(t, s, "?limit=2&offset=4")
	if page1.Count != 2 || page2.Count != 2 || last.Count != 1 {
		t.Fatalf("page sizes = %d/%d/%d, want 2/2/1", page1.Count, page2.Count, last.Count)
	}
	if page1.Total != 5 || page1.Limit != 2 || page1.Offset != 0 {
		t.Errorf("page1 metadata total=%d limit=%d offset=%d, want 5/2/0", page1.Total, page1.Limit, page1.Offset)
	}
	if last.Total != 5 {
		t.Errorf("last page total = %d, want 5", last.Total)
	}

	// Paging must tile the ordered list exactly: no gap, no repeat.
	var walked []string
	for _, pg := range []modelsResponse{page1, page2, last} {
		walked = append(walked, modelIDs(pg)...)
	}
	if got := joinIDs(walked); got != joinIDs(modelIDs(all)) {
		t.Fatalf("paged walk = %s, want the unpaged order %s", got, joinIDs(modelIDs(all)))
	}
}

// TestModelsListSortParameters covers the query string the console and CLI will
// send, and pins that repeating a query is reproducible.
func TestModelsListSortParameters(t *testing.T) {
	s := newModelsServer()

	cases := []struct {
		query string
		want  string
	}{
		// Created times were assigned 3000/1000/2000/4000/5000 on purpose, so
		// creation order and name order disagree and a sort that silently did
		// nothing would be caught.
		{"?sort=created", "bravo,charlie,alpha,delta,echo"},
		{"?sort=created&order=desc", "echo,delta,alpha,charlie,bravo"},
		// State names order lexicographically: available, degraded, quarantined.
		{"?sort=state", "alpha,bravo,charlie,delta,echo"},
		{"?sort=id", "alpha,bravo,charlie,delta,echo"},
		{"?sort=id&order=desc", "echo,delta,charlie,bravo,alpha"},
		{"?sort=nonsense", "alpha,bravo,charlie,delta,echo"}, // falls back to state
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			got := joinIDs(modelIDs(getModels(t, s, tc.query)))
			if got != tc.want {
				t.Fatalf("GET %s = %s, want %s", tc.query, got, tc.want)
			}
			// Same parameters twice, same rows in the same order: a console that
			// re-fetches must not see the table reshuffle under the user.
			again := joinIDs(modelIDs(getModels(t, s, tc.query)))
			if again != got {
				t.Fatalf("second GET %s = %s, first returned %s", tc.query, again, got)
			}
		})
	}
}

// TestModelsListFilters keeps the pre-existing query parameters working, since
// the console's filter bar depends on them and T4 changed how they are applied.
func TestModelsListFilters(t *testing.T) {
	s := newModelsServer()

	cases := []struct {
		query string
		want  string
	}{
		{"?state=available", "alpha,bravo"},
		{"?state=degraded", "charlie,delta"},
		{"?source=src", "alpha,bravo,charlie,delta,echo"},
		{"?free=true", "alpha,bravo,charlie,echo"},
		{"?q=ar", "charlie"},
		{"?q=AR", "charlie"},
		{"?state=available&free=true&sort=created", "bravo,alpha"},
		{"?q=zzz", ""},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			r := getModels(t, s, tc.query)
			if got := joinIDs(modelIDs(r)); got != tc.want {
				t.Fatalf("GET %s = %q, want %q", tc.query, got, tc.want)
			}
			if r.Total != len(r.Models) {
				t.Errorf("total = %d but returned %d rows; an unpaged filter query should have total == count",
					r.Total, len(r.Models))
			}
		})
	}
}

// TestModelsListEmptyPageShape checks the boundary a console hits at the end of
// the list: the models array must still be a JSON array, not null, or the
// frontend's map() throws instead of rendering an empty table.
func TestModelsListEmptyPageShape(t *testing.T) {
	s := newModelsServer()
	r := getModels(t, s, "?offset=99")
	if r.Count != 0 || r.Total != 5 {
		t.Fatalf("count=%d total=%d, want 0/5", r.Count, r.Total)
	}
	if r.Models == nil {
		t.Error("models is null; the console would fail to render an empty page")
	}
}

// TestModelsListRequiresAuth keeps the guard honest: adding query parameters
// must not create a way to read the pool without a token.
func TestModelsListRequiresAuth(t *testing.T) {
	h := newModelsServer().Routes(auth.NewAdminAuth("test-admin-token"))
	for _, query := range []string{"", "?limit=50&offset=100&sort=created&order=desc"} {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/models"+query, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous GET %q = %d, want 401", query, rec.Code)
		}
	}
}
