package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAPIErrorAndWrap(t *testing.T) {
	h := Wrap(func(w http.ResponseWriter, r *http.Request) (any, error) {
		return nil, BadRequest("参数非法", map[string]any{"field": "code"})
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/test", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body["error"]["code"] != "BAD_REQUEST" || body["error"]["field"] != "code" {
		t.Fatalf("unexpected error body: %+v", body)
	}
}

func TestReadJSONLimitAndEmpty(t *testing.T) {
	var out map[string]any
	req := httptest.NewRequest(http.MethodPost, "/api/test", strings.NewReader(""))
	if err := ReadJSON(req, &out); err != nil {
		t.Fatalf("empty body should succeed, got %v", err)
	}

	huge := strings.Repeat("a", MaxBodyBytes+10)
	reqHuge := httptest.NewRequest(http.MethodPost, "/api/test", strings.NewReader(huge))
	if err := ReadJSON(reqHuge, &out); err == nil {
		t.Fatalf("expected error for oversized body")
	}
}

func TestSPAHandler(t *testing.T) {
	dir := t.TempDir()
	assetsDir := filepath.Join(dir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app-AbCd1234.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}

	handler := NewSPAHandler(dir)

	// Unknown /api/* -> JSON 404
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/missing", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "NOT_FOUND") {
		t.Fatalf("expected JSON 404, got %d %s", rec.Code, rec.Body.String())
	}

	// Hashed asset -> immutable cache header
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app-AbCd1234.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable asset, got %d %s", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// SPA route -> index.html with no-cache
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/futures", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("expected index.html no-cache, got %d %s", rec.Code, rec.Header().Get("Cache-Control"))
	}
}
