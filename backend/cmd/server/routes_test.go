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
	req := httptest.NewRequest("GET", "/api/workbench/research", nil)
	if _, pattern := mux.Handler(req); pattern != "GET /api/workbench/research" {
		t.Fatal(pattern)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/ops/research/desk", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected retired /api/ops/research/desk to return 404, got %d", w.Code)
	}
}
