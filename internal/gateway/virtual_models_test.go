package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
)

// fetchModels performs GET /v1/models (with the given query) and decodes it.
func fetchModels(t *testing.T, public *httptest.Server, query string) modelList {
	t.Helper()
	resp, err := http.Get(public.URL + "/v1/models" + query)
	if err != nil {
		t.Fatalf("get %q: %v", query, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var list modelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return list
}

// TestModelListAdvertisesVirtualModels is the feature: an agent client picks a
// model from GET /v1/models, so a name the gateway accepts but does not list is
// a name that client can never choose.
func TestModelListAdvertisesVirtualModels(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")

	got := map[string]modelListEntry{}
	for _, e := range list.Data {
		got[e.ID] = e
	}
	for _, v := range router.VirtualModels() {
		e, ok := got[v.ID]
		if !ok {
			t.Fatalf("%q is missing from /v1/models; an agent client cannot select it", v.ID)
		}
		if e.Object != "model" {
			t.Errorf("%q object = %q, want \"model\"", v.ID, e.Object)
		}
		if e.OwnedBy != virtualModelOwner {
			t.Errorf("%q owned_by = %q, want %q so a client can tell a policy from a model",
				v.ID, e.OwnedBy, virtualModelOwner)
		}
		if e.Description == "" {
			t.Errorf("%q has no description", v.ID)
		}
		if e.Created != 0 {
			t.Errorf("%q created = %d, want 0: a policy has no release date", v.ID, e.Created)
		}
	}
}

// TestModelListListsVirtualModelsFirst puts the default policy where a user sees
// it without scrolling past twenty catalog entries.
func TestModelListListsVirtualModelsFirst(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")
	if len(list.Data) == 0 || list.Data[0].ID != router.VirtualAuto {
		t.Fatalf("first entry = %+v, want %q", list.Data, router.VirtualAuto)
	}
	// Catalog entries must keep their own metadata untouched.
	last := list.Data[len(list.Data)-1]
	if last.ID != "mock/ready:free" || last.OwnedBy == virtualModelOwner {
		t.Fatalf("catalog entry = %+v, want the real model with its source id", last)
	}
	if last.Description != "" {
		t.Errorf("catalog entry gained a description: %q", last.Description)
	}
}

// TestVirtualModelsAreListedForEveryScope keeps the advertised choices stable.
// A scope filter describes the pool, and the virtual models are not part of it,
// so ?scope=all must not change what a client can select.
func TestVirtualModelsAreListedForEveryScope(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
			entry("mock/pending:free", 3000, true, pool.StateCandidate),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	for _, query := range []string{"", "?scope=all", "?scope=available", "?scope=free", "?scope=bogus"} {
		list := fetchModels(t, public, query)
		for _, v := range router.VirtualModels() {
			found := false
			for _, e := range list.Data {
				if e.ID == v.ID {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("query %q: %q missing from the list", query, v.ID)
			}
		}
	}
}

// TestVirtualModelsAreListedOnAnEmptyPool covers the fresh-install moment, which
// is when a client most needs a name to send: discovery has not run yet, so the
// pool is empty. The policy names are still valid requests, and hiding them
// would leave a client with nothing to select.
func TestVirtualModelsAreListedOnAnEmptyPool(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")
	if len(realModelIDs(list)) != 0 {
		t.Fatalf("expected an empty catalog, got %v", realModelIDs(list))
	}
	if len(list.Data) != len(router.VirtualModels()) {
		t.Fatalf("list = %+v, want only the %d virtual models", list.Data, len(router.VirtualModels()))
	}
}

// TestAdvertisedVirtualModelIsRoutable closes the loop: every name the list
// advertises must be usable as a request model, or the feature would advertise
// something the gateway then refuses.
func TestAdvertisedVirtualModelIsRoutable(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	for _, v := range router.VirtualModels() {
		if !router.IsVirtual(v.ID) {
			t.Fatalf("advertised %q but the router does not accept it", v.ID)
		}
	}
}
