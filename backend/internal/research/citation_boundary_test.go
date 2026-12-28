package research

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestBindCells(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,attempt_count,status,scope_key,formal,side_effect_policy) VALUES(501,1,'running','trend_shadow',0,'none')`); err != nil {
		t.Fatal(err)
	}
	scope := Scope{RunID: 501, Attempt: 1, Branch: "test", At: time.Now().UTC(), Grant: TrendGrant}
	session, err := NewSession(store, scope)
	if err != nil {
		t.Fatal(err)
	}
	table := Table{
		Columns: []string{"value", "missing", "label"},
		Types:   []string{"BIGINT", "BIGINT", "VARCHAR"},
		Rows:    [][]any{{int64(-7), nil, "note"}, {json.Number("20"), json.Number("3"), "note"}},
	}
	p, err := session.save(ctx, Evidence{Analysis: &Analysis{}}, table, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sh := Shadow{Scope: scope, Evidence: session.Manifest()}
	row := func(n int) *int { return new(n) }
	number := func(v string) *json.Number { return new(json.Number(v)) }
	citation := func(n int, column, value string) Citation {
		return Citation{Handle: p.Handle, Row: row(n), Column: column, Value: number(value)}
	}
	check := func(conclusion string, citations []Citation, want string, wantErr string) {
		t.Helper()
		got, err := bindCells(store, &sh, Finding{Conclusion: conclusion, Handles: []string{p.Handle}, Citations: citations})
		if wantErr == "" {
			if err != nil || got != want {
				t.Errorf("conclusion %q: got (%q, %v), want %q", conclusion, got, err, want)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("conclusion %q: got (%q, %v), want error containing %q", conclusion, got, err, wantErr)
		}
	}

	negative := citation(0, "value", "-7")
	check("变化 {{1}}，维持 {{1}}，仍为 {{1}}。", []Citation{negative}, "变化 -7，维持 -7，仍为 -7。", "")
	check("变化 {{1}}，核查 {{2}}，维持 {{1}}。", []Citation{negative, negative}, "", "位置重复")
	check("变化 {{1}}；另一个单元格 {{2}}。", []Citation{negative, citation(0, "value", "-7")}, "", "位置重复")
	check("变化 {{1}}。", []Citation{citation(0, "value", "")}, "", "数值超出范围")
	check("变化 {{1}}。", []Citation{citation(0, "missing", "3")}, "", "必须为非空数值")
	check("变化 {{1}}。", []Citation{citation(1, "missing", "3")}, "变化 3。", "")
	check("变化 {{1}}。", []Citation{citation(1, "label", "20")}, "", "必须为非空数值")

	check("变化 {{1}}。", []Citation{citation(0, "value", "7")}, "", "与结果不符")
	for _, bad := range []string{"--7", "+-7", "-- -7", "-+7"} {
		check("变化 {{1}}。", []Citation{citation(0, "value", bad)}, "", "数值超出范围")
	}
	for _, forged := range []string{"变化 -{{1}}。", "变化 −{{1}}。", "变化 －{{1}}。", "变化 ﹣{{1}}。", "变化 +{{1}}。", "变化 - {{1}}。", "变化 {{1}}{{2}}。", "变化 {{1}}.{{2}}。", "变化 {{1}}．{{2}}。"} {
		check(forged, []Citation{negative, citation(1, "value", "3")}, "", "数字不可拼接")
	}
}
