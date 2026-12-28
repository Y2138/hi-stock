package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hi-stock/backend/internal/api/market"
	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/storage"
)

func TestAPIRoutesCoexist(t *testing.T) {
	store, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mux := http.NewServeMux()
	market.Register(mux, store)
	workbench.Register(mux, store, nil)
	ops.Register(mux, store, ops.Hooks{})
	for _, path := range []string{"/api/workbench/research", "/api/ops/research/desk"} {
		req := httptest.NewRequest("GET", path, nil)
		if _, pattern := mux.Handler(req); pattern != "GET "+path {
			t.Fatal(pattern)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/ops/research/desk", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
}
