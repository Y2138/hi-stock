package ops

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentDataSchema(t *testing.T) {
	ta := newTestAPI(t, Hooks{})

	req := httptest.NewRequest(http.MethodGet, "/api/agent/schema?columns=false", nil)
	rec := httptest.NewRecorder()
	ta.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		BlockedTables []string         `json:"blocked_tables"`
		DuckDB        []agentTableInfo `json:"duckdb"`
		SQLite        []agentTableInfo `json:"sqlite"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.DuckDB) == 0 {
		t.Fatalf("expected duckdb tables")
	}
	if len(resp.SQLite) == 0 {
		t.Fatalf("expected sqlite tables")
	}
	for _, tbl := range resp.SQLite {
		if agentBlockedTables[strings.ToLower(tbl.Name)] {
			t.Fatalf("blocked table %q should not be returned", tbl.Name)
		}
	}

	// Single table with columns
	req2 := httptest.NewRequest(http.MethodGet, "/api/agent/schema?db=duckdb&table=market_bar", nil)
	rec2 := httptest.NewRecorder()
	ta.mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 struct {
		DuckDB []agentTableInfo `json:"duckdb"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp2.DuckDB) != 1 || resp2.DuckDB[0].Name != "market_bar" || len(resp2.DuckDB[0].Columns) == 0 {
		t.Fatalf("unexpected market_bar schema: %+v", resp2.DuckDB)
	}

	// Blocked table request should fail with 400
	req3 := httptest.NewRequest(http.MethodGet, "/api/agent/schema?db=sqlite&table=system_setting", nil)
	rec3 := httptest.NewRecorder()
	ta.mux.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blocked table, got %d", rec3.Code)
	}
}

func TestAgentDataQueryReadOnlyAndGuardrails(t *testing.T) {
	ta := newTestAPI(t, Hooks{})

	// 1. Valid SQLite query with limit truncation
	body := `{"db":"sqlite","sql":"SELECT 1 AS a UNION ALL SELECT 2 UNION ALL SELECT 3","limit":2}`
	req := httptest.NewRequest(http.MethodPost, "/api/agent/query", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	ta.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sqlite query status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct {
		DB        string           `json:"db"`
		Columns   []string         `json:"columns"`
		Rows      []map[string]any `json:"rows"`
		RowCount  int              `json:"row_count"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.RowCount != 2 || !res.Truncated {
		t.Fatalf("expected 2 rows truncated=true, got count=%d truncated=%v", res.RowCount, res.Truncated)
	}

	// 2. Valid DuckDB query
	duckBody := `{"db":"duckdb","sql":"WITH x AS (SELECT '600519.SH' AS sym) SELECT sym FROM x;"}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/agent/query", bytes.NewBufferString(duckBody))
	rec2 := httptest.NewRecorder()
	ta.mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("duckdb query status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// 3. Guardrails: writes, multi-statement, blocked tables must all be rejected
	rejected := []string{
		`{"db":"sqlite","sql":"DELETE FROM job_definition"}`,
		`{"db":"sqlite","sql":"SELECT 1; DROP TABLE job_definition"}`,
		`{"db":"sqlite","sql":"PRAGMA table_info(system_setting)"}`,
		`{"db":"sqlite","sql":"SELECT * FROM system_setting"}`,
		`{"db":"sqlite","sql":"SELECT api_key FROM llm_provider"}`,
		`{"db":"sqlite","sql":"SELECT webhook FROM notification_setting"}`,
		`{"db":"sqlite","sql":"SELECT smtp_password FROM email_notification_setting"}`,
		`{"db":"duckdb","sql":"COPY (SELECT 1) TO '/tmp/x.csv'"}`,
	}
	for _, payload := range rejected {
		r := httptest.NewRequest(http.MethodPost, "/api/agent/query", bytes.NewBufferString(payload))
		w := httptest.NewRecorder()
		ta.mux.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for %s, got %d body=%s", payload, w.Code, w.Body.String())
		}
	}
}
