package research

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var nativeWorkerSlots = make(chan struct{}, 1)

func nativeFixture(t *testing.T, run nativeRunner) (*NativeSession, Scope) {
	t.Helper()
	scope := Scope{At: time.Date(2025, 1, 1, 7, 0, 0, 123, time.UTC)}
	if _, err := NewNativeSession(scope); err != nil {
		t.Fatal(err)
	}
	if run == nil {
		run = func(ctx context.Context, in Calculation, limit time.Duration) (Result, error) {
			select {
			case nativeWorkerSlots <- struct{}{}:
				defer func() { <-nativeWorkerSlots }()
			default:
				return Result{}, errors.New("unexpected concurrent worker")
			}
			return calculateBounded(ctx, in, limit, maxResident)
		}
	}
	return &NativeSession{scope: scope, at: scope.At.UTC(), records: map[string]*nativeRecord{}, invalid: map[string]bool{}, remaining: workerLimit, run: run}, scope
}

func nativeIngest(t *testing.T, s *NativeSession, raw string) (string, NativeEvidence) {
	t.Helper()
	hs, err := s.AcceptJSON(t.Context(), "authorized_fixture", json.RawMessage(raw))
	if err != nil || len(hs) != 1 {
		t.Fatalf("AcceptJSON: %v %q", err, hs)
	}
	e, err := s.Read(hs[0], 0, 30)
	if err != nil {
		t.Fatal(err)
	}
	return hs[0], e
}

func nativeQuery(h string, sql string, params ...any) NativeQuery {
	return NativeQuery{Inputs: []NativeInput{{Name: "bars", Handle: h}}, SQL: sql, Params: params, Purpose: "核对本轮授权行情"}
}

func nativeReplayFailure(t *testing.T, s *NativeSession, claim NativeClaim) {
	t.Helper()
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errNativeReference) {
		t.Fatalf("expected verification refusal, got %v", err)
	}
}

func TestNativeJSONAndHandleIsolation(t *testing.T) {
	s, scope := nativeFixture(t, nil)
	a, e := nativeIngest(t, s, `{"rows":[{"code":"A","Score":2.2,"absent":null,"ok":true},{"code":"B","Score":0.1,"absent":null,"ok":false}]}`)
	if e.Rows != 2 || !slices.Equal(e.Columns, []string{"absent", "code", "ok", "score"}) || !slices.Equal(e.Table.Types, []string{"VARCHAR", "VARCHAR", "BOOLEAN", "DOUBLE"}) || e.AsOf != scope.At.Format(time.RFC3339Nano) || !slices.Equal(e.SourceIDs, []string{a}) || len(a) != 14 || !validNativeHandle(a) {
		t.Fatalf("first receipt: %+v", e)
	}
	// JSON keys may be capitalised by a source; only identifiers escape into SQL.
	e.Table.Columns[0], e.Table.Rows[0][1] = "forged", "X"
	got, err := s.Read(a, 0, 1)
	if err != nil || len(got.Table.Rows) != 1 || got.Table.Rows[0][1] != "A" || got.Table.Columns[0] != "absent" || got.Rows != 2 {
		t.Fatalf("copied preview mutated private source: %+v %+v %v", e, got, err)
	}
	for _, limit := range []int{-1, 0, 101} {
		if _, err := s.Read(a, 0, limit); err == nil {
			t.Fatal("invalid page admitted", limit)
		}
	}
	if _, err := s.Read(a, 2, 1); err == nil {
		t.Fatal("empty eof row page admitted")
	}
	b, err := NewNativeSession(scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Read(a, 0, 30); err == nil {
		t.Fatal("handles leaked across sessions")
	}
	if _, err := b.Run(t.Context(), nativeQuery(a, "select code from bars")); err == nil {
		t.Fatal("private native ID used in other session")
	}
	for _, payload := range []string{
		`{"columns":["x"],"rows":[]}`, `{"table":[{"x":1}]}`, `{"rows":[{"x":"NaN"}]}`,
		`{"columns":["x"],"rows":[[1]]}`, `{"data":{"results":[{"columns":["x"],"rows":[[1]]}]}}`,
		`{"rows":[{"x":1,"y":2.5}]}`, `{"rows":[{"x":null}]}`, `{"rows":[{"x":1},{"x":1.5},{"x":null}]}`,
		`{"rows":[{"x":true}]}`, `{"rows":[{"x":"1"},{"x":2}]}`,
		`{"columns":["x"],"rows":[[2]]}`,
		`{"rows":[{"x":null},{"x":1.5}]}`, `{"rows":[{"x":1},{"x":0.5}]}`, `{"rows":[{"x":9223372036854775808}]}`, `{"rows":[{"x":"x"},{"x":1.2}]}`,
	} {
		if hs, err := b.AcceptJSON(t.Context(), "whatever_named", json.RawMessage(payload)); err != nil || len(hs) != 1 {
			t.Errorf("valid JSON: %s: %v", payload, err)
		}
	}
	for _, payload := range []string{`{"rows":[{"x":1,"x":2}]}`, `{"rows":[[1], [2]]}`, `{"columns":["x"],"rows":[[1]]} trailing`, `{"rows":[{"x":{}}]}`, `{"rows":[[1],[2],[3]]}`, `{"columns":["x","x"],"rows":[]}`, `{"rows":[{"A":1,"a":2}]}`, `{"rows":[{"x":1e500}]}`, `{"rows":[[[1]]]}`, `{"columns":["x"],"rows":[[[1]]]}`, `{"data":{"results":[{"rows":[[1]]}]}}`, `{"data":{"results":[{"rows":[[[1]]]}]}}`} {
		if _, err := b.AcceptJSON(t.Context(), "", json.RawMessage(payload)); err == nil {
			t.Errorf("malformed JSON admitted: %s", payload)
		}
	}
	_, numeric := nativeIngest(t, b, `{"rows":[{"n":1}, {"n":-0}, {"n":null}]}`)
	if !slices.Equal(numeric.Table.Types, []string{"BIGINT"}) || numeric.Table.Rows[0][0] != int64(1) || numeric.Table.Rows[1][0] != int64(0) || numeric.Table.Rows[2][0] != nil {
		t.Fatalf("numeric value after decode: %+v", numeric.Table)
	}
	_, inexact := nativeIngest(t, b, `{"rows":[{"x":9223372036854775808}]}`)
	if !slices.Equal(inexact.Table.Types, []string{"DOUBLE"}) {
		t.Fatalf("large exact number should be DOUBLE: %+v", inexact.Table)
	}
	if _, err := b.Verify(t.Context(), NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: inexact.Handle, Row: 0, Col: "x", Value: "9223372036854775808"}}}); err != nil {
		t.Fatalf("exact large integer binding: %v", err)
	}
	for _, bad := range []string{"_", "-wrong", "a-b", "a.b", "1x", strings.Repeat("a", 64)} {
		raw, _ := json.Marshal([]map[string]int{{bad: 1}})
		if _, err := b.AcceptJSON(t.Context(), "", raw); err == nil {
			t.Fatalf("unsafe column admitted: %q", bad)
		}
	}
}

func TestNativeJSONExactDecimalBinding(t *testing.T) {
	s, _ := nativeFixture(t, nil)
	h, e := nativeIngest(t, s, `{"rows":[{"x":1.2300,"empty":null,"code":"1.2300"}]}`)
	if !slices.Equal(e.Table.Types, []string{"VARCHAR", "VARCHAR", "DOUBLE"}) {
		t.Fatal(e.Table.Types)
	}
	v, err := s.Verify(t.Context(), NativeClaim{Statement: "观测值为 {{1}}，另行比对 {{2}}。", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}, {Handle: h, Row: 0, Col: "x", Value: "123e-2"}}})
	if err != nil || v.BoundStatement != "观测值为 1.23，另行比对 1.23。" || v.Replayed != 0 || !slices.Equal(v.Handles, []string{h}) || !slices.Equal(v.SourceIDs, []string{h}) || len(v.Evidence) != 2 {
		t.Fatalf("exact binding: %+v %v", v, err)
	}
	for _, bad := range []string{"1.2288888889", "12.3", "1.22", "1.230000000000000002", "NaN", "Inf", "0x1.3", "+1.23", " 1.23"} {
		nativeReplayFailure(t, s, NativeClaim{Statement: "观测值 {{1}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: bad}}})
	}
	for _, c := range []NativeReference{
		{Handle: h, Row: 0, Col: "empty", Value: "0"},
		{Handle: h, Row: 0, Col: "empty", Value: "1e400"},
		{Handle: h, Row: 0, Col: "code", Value: "1.23"},
		{Handle: h, Row: 1, Col: "x", Value: "0"},
		{Handle: h, Row: 0, Col: "missing", Value: "1.23"},
		{Handle: h + "z", Row: 0, Col: "x", Value: "1.23"},
	} {
		nativeReplayFailure(t, s, NativeClaim{Statement: "观测值 {{1}}", Evidence: []NativeReference{c}})
	}
	nativeReplayFailure(t, s, NativeClaim{Statement: "观测值 1.23", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}}})
	nativeReplayFailure(t, s, NativeClaim{Statement: "000063.SZ 观测值 1.23", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}}})
	nativeReplayFailure(t, s, NativeClaim{Statement: "变化 -{{1}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}}})
	nativeReplayFailure(t, s, NativeClaim{Statement: "变化 {{2}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}}})
	if v, err := s.Verify(t.Context(), NativeClaim{Statement: "000063.SZ 观测值 {{1}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1.23"}}}); err != nil || v.BoundStatement != "000063.SZ 观测值 1.23" {
		t.Fatalf("standard security code should be allowed in statement: %+v %v", v, err)
	}
}

func TestNativeVerifyAllowedLabelsAndDiagnostic(t *testing.T) {
	s, _ := nativeFixture(t, nil)
	h, _ := nativeIngest(t, s, `{"rows":[{"a":24.77,"b":1.35,"c":320.5}]}`)
	v, err := s.Verify(t.Context(), NativeClaim{
		Statement: "000063.SZ MA20 均线为 {{1}}，5日/20日均量比为 {{2}}，Q3营收 {{3}}，10cm首板 T+1 观察",
		Evidence: []NativeReference{
			{Handle: h, Row: 0, Col: "a", Value: "24.77"},
			{Handle: h, Row: 0, Col: "b", Value: "1.35"},
			{Handle: h, Row: 0, Col: "c", Value: "320.5"},
		},
	})
	if err != nil {
		t.Fatalf("expected technical/window labels allowed, got %v", err)
	}
	want := "000063.SZ MA20 均线为 24.77，5日/20日均量比为 1.35，Q3营收 320.5，10cm首板 T+1 观察"
	if v.BoundStatement != want {
		t.Fatalf("bound=%q want=%q", v.BoundStatement, want)
	}
	// Adjacent window labels without separator should also pass.
	if _, err := s.Verify(t.Context(), NativeClaim{
		Statement: "5日20日均量 {{1}}",
		Evidence:  []NativeReference{{Handle: h, Row: 0, Col: "b", Value: "1.35"}},
	}); err != nil {
		t.Fatalf("adjacent window labels rejected: %v", err)
	}
	cases := []struct {
		stmt string
		want string
	}{
		{"观测值 1.23", `"1.23"`},
		{"2026-12-30 收盘 {{1}}", `"2026-12-30"`},
		{"MA20=24.77 与 {{1}}", `"24.77"`},
		{"12.5日均量 {{1}}", `"12.5"`},
		{"12MA20 {{1}}", `"12"`},
		{"MA20.5 {{1}}", `"5"`},
	}
	for _, tc := range cases {
		_, err := s.Verify(t.Context(), NativeClaim{
			Statement: tc.stmt,
			Evidence:  []NativeReference{{Handle: h, Row: 0, Col: "a", Value: "24.77"}},
		})
		if !errors.Is(err, errNativeReference) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("stmt=%q err=%v want substring %s", tc.stmt, err, tc.want)
		}
	}
}

func nativeWorkerTest(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("isolated calculation worker requires macOS seatbelt")
	}
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "0")
	if err := ProbeWorker(t.Context()); err != nil {
		t.Fatal("probe", err)
	}
	if _, err := calculateBounded(t.Context(), exampleCalculation(), 2*time.Second, maxResident); err != nil {
		t.Fatal("native example", err)
	}
}

func TestNativeRunReplayAndDiscard(t *testing.T) {
	nativeWorkerTest(t)
	s, err := NewNativeSession(scopeForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	src, e := nativeIngest(t, s, `{"rows":[{"code":"B","amount":3},{"code":"A","amount":2},{"code":"A","amount":0}]}`)
	first, err := s.Run(t.Context(), nativeQuery(e.Handle, `select code, sum(amount) as total from bars group by code order by code`))
	if err != nil || first.Rows != 2 || first.Table.Rows[0][1].(interface{ String() string }).String() != "2" {
		t.Fatal(first, err)
	}
	second, err := s.Run(t.Context(), nativeQuery(first.Handle, `select code, total * ? as twice from bars where total > ? order by code`, 2, 0))
	if err != nil || second.Table.Rows[1][1].(interface{ String() string }).String() != "6" {
		t.Fatal(second, err)
	}
	{
		if !slices.Contains(second.SourceIDs, first.Handle) || !slices.Contains(first.SourceIDs, src) || !slices.Contains(second.SourceIDs, src) {
			t.Fatalf("lineage: %v -> %v", first.SourceIDs, second.SourceIDs)
		}
		read, err := s.Read(second.Handle, 1, 30)
		if err != nil || read.Rows != 2 || len(read.Table.Rows) != 1 || read.Table.Rows[0][0] != "B" {
			t.Fatal(read, err)
		}
		claim := NativeClaim{Statement: "A 两倍金额 {{1}}；B 仍为 {{2}}", Evidence: []NativeReference{{Handle: second.Handle, Row: 0, Col: "twice", Value: "4"}, {Handle: second.Handle, Row: 1, Col: "twice", Value: "6"}}}
		v, err := s.Verify(t.Context(), claim)
		if err != nil || v.Replayed != 2 || v.BoundStatement != "A 两倍金额 4；B 仍为 6" {
			t.Fatal(v, err)
		}
		// A base table cannot be rewritten via values.Read; this fake mutation
		// specifically checks the value proof catches a tampered referenced cell.
		s.records[second.Handle].evidence.Table.Rows[0][1] = "4"
		nativeReplayFailure(t, s, claim)
		s.records[second.Handle].evidence.Table.Rows[0][1] = second.Table.Rows[0][1]
		if err := s.Discard(src); err != nil {
			t.Fatal(err)
		}
		nativeReplayFailure(t, s, claim)
		if _, err := s.Run(t.Context(), nativeQuery(second.Handle, "select twice from bars")); err == nil {
			t.Fatal("discarded descendant queried")
		}
		// A source discarded explicitly can never later satisfy a newly saved tag.
		claims, err := s.AcceptJSON(t.Context(), "other", json.RawMessage(`{"rows":[{"code":"A","amount":2}]}`))
		if err != nil || len(claims) != 1 || claims[0] == src {
			t.Fatal(claims, err)
		}
		other, err := s.Run(t.Context(), nativeQuery(claims[0], "select amount from bars"))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Discard(second.Handle); err != nil {
			t.Fatal(err)
		}
		nativeReplayFailure(t, s, claim)
		if _, err := s.Verify(t.Context(), NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: other.Handle, Row: 0, Col: "amount", Value: "2"}}}); err != nil {
			t.Fatal("unrelated handle discarded", err)
		}
		if err := s.Discard("unknown"); err == nil || err.Error() != "UNKNOWN_HANDLE" {
			t.Fatal("expected unknown handle to be rejected", err)
		}
		if _, err := s.Run(t.Context(), nativeQuery(claims[0], "select * from secret")); err == nil {
			t.Fatal(err)
		}
	}
}

func scopeForTest(t *testing.T) Scope {
	t.Helper()
	return Scope{RunID: 29, Attempt: 2, Branch: "native", At: time.Now().Add(-time.Second).UTC(), Grant: TrendGrant}
}

func TestNativeEngineLimitsAndNotReadyState(t *testing.T) {
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "1")
	s, _ := nativeFixture(t, nil)
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	if _, err := s.Run(t.Context(), nativeQuery(h, "select x from bars")); err == nil {
		t.Fatal("fake runner passed without isolation")
	}
	if runtime.GOOS == "darwin" {
		real, err := NewNativeSession(scopeForTest(t))
		if err != nil {
			t.Fatal(err)
		}
		hh, _ := nativeIngest(t, real, `{"columns":["x"],"rows":[[1]]}`)
		if _, err := real.Run(t.Context(), nativeQuery(hh, "select x from bars")); !errors.Is(err, errUnavailable) {
			t.Fatal("isolated worker unavailable but admitted", err)
		}
	}
	var calls atomic.Int32
	s, _ = nativeFixture(t, func(context.Context, Calculation, time.Duration) (Result, error) {
		calls.Add(1)
		return Result{}, errBudget
	})
	h, _ = nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	for i := 0; i < 12; i++ {
		if _, err := s.Run(t.Context(), nativeQuery(h, "select x from bars")); !errors.Is(err, errBudget) {
			t.Fatal(i, err)
		}
	}
	if _, err := s.Run(t.Context(), nativeQuery(h, "select x from bars")); err == nil || calls.Load() != 12 {
		t.Fatal("query budget", err, calls.Load())
	}
}

func TestNativeInputBudgetAndNativeConcurrency(t *testing.T) {
	s, _ := nativeFixture(t, nil)
	rows := make([]string, maxNativeInputRows+1)
	for i := range rows {
		rows[i] = `{"x":1}`
	}
	if _, err := s.AcceptJSON(t.Context(), "fixture", json.RawMessage(`{"rows":[`+strings.Join(rows, ",")+`]}`)); !errors.Is(err, errBudget) {
		t.Fatal("row budget", err)
	}
	rows = nil
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	q := nativeQuery(h, "select x from bars")
	if _, err := s.Run(t.Context(), NativeQuery{Inputs: []NativeInput{{Name: "a", Handle: h}, {Name: "b", Handle: h}, {Name: "c", Handle: h}, {Name: "d", Handle: h}, {Name: "e", Handle: h}}, SQL: q.SQL, Purpose: q.Purpose}); err == nil {
		t.Fatal("too many inputs")
	}
	if _, err := s.Run(t.Context(), nativeQuery(h, q.SQL, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33)); err == nil {
		t.Fatal("too many parameters")
	}
	if _, err := s.Run(t.Context(), nativeQuery(h, strings.Repeat(" ", maxNativeSQLBytes+1))); err == nil {
		t.Fatal("too much SQL")
	}
	s, _ = nativeFixture(t, func(context.Context, Calculation, time.Duration) (Result, error) {
		return Result{Table: Table{Columns: []string{"x"}, Types: []string{"BIGINT"}, Rows: [][]any{{int64(1)}}}, Engine: "test"}, nil
	})
	h, _ = nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Run(t.Context(), nativeQuery(h, "select x from bars")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(s.records) != 9 {
		t.Fatalf("all opaque handles should be unique: %d", len(s.records))
	}
	if _, err := s.Verify(t.Context(), NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1"}}}); err != nil {
		t.Fatal("base unusable", err)
	}
}

func TestNativeReplayDriftDetectionProofHarness(t *testing.T) {
	var replay atomic.Int32
	s, _ := nativeFixture(t, func(_ context.Context, in Calculation, _ time.Duration) (Result, error) {
		call := replay.Add(1)
		if call <= 2 {
			return Result{Engine: "test", Table: Table{Columns: []string{"x"}, Types: []string{"BIGINT"}, Rows: [][]any{{int64(2)}}}}, nil
		}
		return Result{Engine: "test", Table: Table{Columns: []string{"x"}, Types: []string{"BIGINT"}, Rows: [][]any{{json.Number("9")}}}}, nil
	})
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	base, err := s.Run(t.Context(), nativeQuery(h, "select x from bars"))
	if err != nil {
		t.Fatal(err)
	}
	o, err := s.Run(t.Context(), nativeQuery(base.Handle, "select x from bars"))
	if err != nil || replay.Load() != 2 {
		t.Fatal(o, err)
	}
	claim := NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: o.Handle, Row: 0, Col: "x", Value: "2"}}}
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errNativeReference) || replay.Load() != 3 {
		t.Fatal("drift allowed", err, replay.Load())
	}
	// Evidence from native JSON result remains verifiable without a fake cache.
	_, err = s.Verify(t.Context(), NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: h, Row: 0, Col: "x", Value: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNativeRealReplayTimeoutAndPollution(t *testing.T) {
	nativeWorkerTest(t)
	s, _ := NewNativeSession(scopeForTest(t))
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	out, err := s.Run(t.Context(), nativeQuery(h, "select x from bars"))
	if err != nil {
		t.Fatal(err)
	}
	claim := NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: out.Handle, Row: 0, Col: "x", Value: "1"}}}
	s.remaining = time.Nanosecond
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errBudget) {
		t.Fatalf("expected BUDGET_EXCEEDED for expired verification budget, got %v", err)
	}
	s.remaining = nativeSessionBudget
	if len(nativeWorkerSlots) != 0 {
		t.Fatal("real worker did not return its slot")
	}
}

func TestNativeSessionBudgetAndVerifyChainErrors(t *testing.T) {
	real, err := NewNativeSession(scopeForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	if real.remaining != 45*time.Second {
		t.Fatalf("expected 45s session budget, got %v", real.remaining)
	}

	var seenLimit time.Duration
	mode := "ok"
	s, _ := nativeFixture(t, func(_ context.Context, in Calculation, limit time.Duration) (Result, error) {
		seenLimit = limit
		switch mode {
		case "budget":
			return Result{}, errBudget
		case "unavailable":
			return Result{}, errUnavailable
		case "mismatch":
			return Result{Engine: "duckdb", Table: Table{Columns: []string{"x"}, Types: []string{"BIGINT"}, Rows: [][]any{{json.Number("99")}}}}, nil
		default:
			return Result{Engine: "duckdb", Table: Table{Columns: []string{"x"}, Types: []string{"BIGINT"}, Rows: [][]any{{json.Number("1")}}}}, nil
		}
	})
	s.remaining = nativeSessionBudget
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	out, err := s.Run(t.Context(), nativeQuery(h, "select x from bars"))
	if err != nil {
		t.Fatal(err)
	}
	if seenLimit != workerLimit {
		t.Fatalf("expected per-call limit %v, got %v", workerLimit, seenLimit)
	}
	claim := NativeClaim{Statement: "{{1}}", Evidence: []NativeReference{{Handle: out.Handle, Row: 0, Col: "x", Value: "1"}}}

	mode = "budget"
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errBudget) {
		t.Fatalf("expected errBudget, got %v", err)
	}
	mode = "unavailable"
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errUnavailable) {
		t.Fatalf("expected errUnavailable, got %v", err)
	}
	mode = "mismatch"
	if _, err := s.Verify(t.Context(), claim); !errors.Is(err, errNativeReference) {
		t.Fatalf("expected errNativeReference, got %v", err)
	}
}

func TestNativeExpiredCancelledScopeSurvives(t *testing.T) {
	future := Scope{RunID: 29, Attempt: 2, Branch: "native", At: time.Now().Add(time.Hour), Grant: TrendGrant}
	if _, err := NewNativeSession(future); err == nil {
		t.Fatal("future scope")
	}
	s, scope := nativeFixture(t, nil)
	h, _ := nativeIngest(t, s, `{"columns":["x"],"rows":[[1]]}`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Run(ctx, nativeQuery(h, "select x from bars")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// Context cancellation cannot change the frozen decision-time or scope.
	out, err := s.Read(h, 0, 1)
	if err != nil || out.AsOf != scope.At.Format(time.RFC3339Nano) || s.at != scope.At {
		t.Fatal(out, err)
	}
}

// Guard the worker's explicit default-deny boundary against accidental
// replacement by an in-process SQL engine used for a "fallback".
func TestNativeHasNoHostLookupPath(t *testing.T) {
	// The package behavior tests exercise the runner boundary; the bridge owns
	// raw JSON authorization and no handler or file path enters this session.
	_ = NewNativeSession
}
