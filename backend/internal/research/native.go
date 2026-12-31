package research

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxNativePayload    = 32 << 20
	maxNativeInputRows  = 120000
	maxNativeReadRows   = 100
	maxNativeSQLBytes   = 8192
	maxNativeArgs       = 32
	nativeSessionBudget = 45 * time.Second
)

type nativeRunner func(context.Context, Calculation, time.Duration) (Result, error)

// NativeSession is a serial, in-memory computation receipt boundary. The
// bridge accepts only result JSON already authorized by the host. No method
// looks up a live market, file, URL or database by tool name or handle.
type NativeSession struct {
	mu        sync.Mutex
	scope     Scope
	at        time.Time
	records   map[string]*nativeRecord
	invalid   map[string]bool
	bytes     int
	rows      int
	inputs    int
	calls     int
	remaining time.Duration
	run       nativeRunner
}

type nativeRecord struct {
	evidence  NativeEvidence
	query     *NativeQuery
	sources   map[string]string // alias -> handle; also the ordered input list
	parents   []string
	engine    string
	discarded bool
}

// NativeHandle is an opaque ID plus the original table returned to the host,
// not to the model. The model only names it in a later query or reference.
type NativeHandle string

type NativeInput struct {
	Name   string `json:"name"`
	Handle string `json:"handle"`
}

// NativeQuery uses the first-version isolated SQL parser and calculation
// worker. Arbitrary handles cannot be used as SQL identifiers: every input
// must declare a fresh local alias. Unknown JSON fields are rejected.
type NativeQuery struct {
	Inputs  []NativeInput `json:"inputs"`
	SQL     string        `json:"sql"`
	Params  []any         `json:"params"`
	Purpose string        `json:"purpose"`
}

type NativeReference struct {
	Handle string `json:"handle"`
	Row    int    `json:"row"`
	Col    string `json:"col"`
	Value  string `json:"value"`
}

type NativeClaim struct {
	Statement string            `json:"statement"`
	Evidence  []NativeReference `json:"evidence"`
}

type NativeEvidence struct {
	Handle         string   `json:"handle"`
	AsOf           string   `json:"as_of"`
	Rows           int      `json:"rows"`
	Columns        []string `json:"columns"`
	Table          *Table   `json:"table,omitempty"`
	SourceIDs      []string `json:"source_ids"`
	Replayed       int      `json:"replayed"`
	Statement      string   `json:"statement,omitempty"`
	BoundStatement string   `json:"bound_statement,omitempty"`
}

type VerifiedReference struct {
	Handle string `json:"handle"`
	Row    int    `json:"row"`
	Col    string `json:"col"`
	Value  string `json:"value"`
}

type VerifiedEvidence struct {
	Statement      string              `json:"statement"`
	BoundStatement string              `json:"bound_statement"`
	Evidence       []VerifiedReference `json:"evidence"`
	Handles        []string            `json:"handles"`
	SourceIDs      []string            `json:"source_ids"`
	Replayed       int                 `json:"replayed"`
}

// NewNativeSession fixes the host decision time. No mutable Scope or wall
// clock is read later: today's data can never be fetched into this attempt.
func NewNativeSession(scope Scope) (*NativeSession, error) {
	if err := validateNativeScope(scope); err != nil {
		return nil, err
	}
	return &NativeSession{scope: scope, at: scope.At.UTC(), records: map[string]*nativeRecord{}, invalid: map[string]bool{}, remaining: nativeSessionBudget, run: func(ctx context.Context, in Calculation, limit time.Duration) (Result, error) {
		return calculateBounded(ctx, in, limit, maxResident)
	}}, nil
}

func validateNativeScope(scope Scope) error {
	if len(scope.Branch) > 256 || !utf8.ValidString(scope.Branch) || scope.At.IsZero() || scope.At.After(time.Now()) {
		return errors.New("INVALID_SCOPE")
	}
	return nil
}

func validNativeHandle(h string) bool {
	return len(h) == 14 && strings.HasPrefix(h, "n_") && identifier.MatchString(h)
}

func (s *NativeSession) handle() (string, error) {
	for range 64 {
		var b [6]byte
		if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
			return "", errUnavailable
		}
		// Random handles are session-local capability IDs, never paths or refs.
		h := fmt.Sprintf("n_%012x", b)
		if _, exists := s.records[h]; !exists && !s.invalid[h] {
			return h, nil
		}
	}
	return "", errUnavailable
}

// AcceptJSON accepts a single already-authorized result table. Hosts must
// call this only for new results from their own authorized tool boundary,
// never for an unvalidated resource URL or an arbitrary model utterance.
// The tool label is not a permission or a source of data. It is not recorded
// in the computation graph and cannot change SQL, scope, lookups or handles.
func (s *NativeSession) AcceptJSON(ctx context.Context, _ string, raw json.RawMessage) ([]string, error) {
	if s == nil {
		return nil, errors.New("INVALID_SCOPE")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	table, err := nativeJSONTable(raw)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(table)
	if err != nil {
		return nil, errors.New("INVALID_TABLE")
	}
	if len(encoded) > maxNativePayload || s.bytes+len(encoded) > 2*maxInput || s.rows+len(table.Rows) > maxNativeInputRows {
		return nil, errBudget
	}
	handle, err := s.handle()
	if err != nil {
		return nil, err
	}
	record := &nativeRecord{
		evidence: NativeEvidence{Handle: handle, AsOf: s.at.Format(time.RFC3339Nano), Rows: len(table.Rows), Columns: slices.Clone(table.Columns), SourceIDs: []string{handle}},
		sources:  map[string]string{},
	}
	record.evidence.Table = &table
	s.records[handle] = record
	s.bytes += len(encoded)
	s.rows += len(table.Rows)
	s.inputs++
	return []string{handle}, nil
}

// Run uses a fresh isolated process and DuckDB per call. A computed result
// becomes an immutable handle in the same way an accepted JSON table does.
func (s *NativeSession) Run(ctx context.Context, q NativeQuery) (NativeEvidence, error) {
	if s == nil {
		return NativeEvidence{}, errors.New("INVALID_SCOPE")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return NativeEvidence{}, err
	}
	if s.calls >= 12 || s.remaining <= 0 || s.rows >= 300000 {
		return NativeEvidence{}, errBudget
	}
	if len(q.Inputs) < 1 || len(q.Inputs) > 4 || len(q.Params) > maxNativeArgs || len(q.SQL) > maxNativeSQLBytes || strings.TrimSpace(q.Purpose) == "" {
		return NativeEvidence{}, errors.New("INVALID_QUERY")
	}
	if len(q.Purpose) > 512 || !utf8.ValidString(q.Purpose) || strings.ContainsRune(q.Purpose, 0) {
		return NativeEvidence{}, errors.New("INVALID_QUERY")
	}
	in := Calculation{Inputs: map[string]Table{}, Params: q.Params, SQL: q.SQL, RequireData: true}
	sources := map[string]string{}
	scanned := s.rows
	for _, a := range q.Inputs {
		if !identifier.MatchString(a.Name) || sources[a.Name] != "" || !validNativeHandle(a.Handle) {
			return NativeEvidence{}, errors.New("INVALID_INPUTS")
		}
		r, ok := s.records[a.Handle]
		if !ok || r.discarded {
			return NativeEvidence{}, errors.New("UNKNOWN_HANDLE")
		}
		scanned += len(r.evidence.Table.Rows)
		if scanned > 300000 {
			return NativeEvidence{}, errBudget
		}
		sources[a.Name] = r.evidence.Handle
		in.Inputs[a.Name] = *r.evidence.Table
	}
	if scanned > 300000 {
		return NativeEvidence{}, errBudget
	}
	s.calls++
	start := time.Now()
	timeout := min(s.remaining, workerLimit)
	defer func() { s.remaining -= time.Since(start) }()
	if s.run == nil {
		return NativeEvidence{}, errUnavailable
	}
	out, err := s.run(ctx, in, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return NativeEvidence{}, ctx.Err()
		}
		return NativeEvidence{}, err
	}
	if err := ctx.Err(); err != nil {
		return NativeEvidence{}, err
	}
	if out.Engine == "" || !validNativeTable(out.Table) {
		return NativeEvidence{}, errUnavailable
	}
	provenance, err := s.parents(sources)
	if err != nil {
		return NativeEvidence{}, err
	}
	handle, err := s.handle()
	if err != nil {
		return NativeEvidence{}, err
	}
	table := cloneNativeTable(out.Table)
	parents := []string{}
	for _, h := range provenance {
		for _, p := range s.records[h].parents {
			if !slices.Contains(parents, p) {
				parents = append(parents, p)
			}
		}
		parents = append(parents, h)
	}
	parents = slices.Compact(slices.Sorted(slices.Values(parents)))
	provenance = slices.Clone(parents)
	sources = cloneParamsMap(sources)
	query := q
	query.Inputs = slices.Clone(q.Inputs)
	query.Params = slices.Clone(q.Params)
	s.records[handle] = &nativeRecord{evidence: NativeEvidence{Handle: handle, AsOf: s.at.Format(time.RFC3339Nano), Rows: len(table.Rows), Columns: slices.Clone(table.Columns), Table: &table, SourceIDs: provenance}, query: &query, sources: sources, parents: parents, engine: out.Engine}
	s.rows += len(s.records[handle].evidence.Table.Rows)
	return s.view(handle)
}

func (s *NativeSession) view(handle string) (NativeEvidence, error) {
	r, ok := s.records[handle]
	if !ok || r.evidence.Table == nil {
		return NativeEvidence{}, errors.New("UNKNOWN_HANDLE")
	}
	e := r.evidence
	e.SourceIDs = slices.Clone(e.SourceIDs)
	e.Columns = slices.Clone(e.Columns)
	table := cloneNativeTable(*r.evidence.Table)
	e.Table = &table
	return e, nil
}

func (s *NativeSession) parents(sources map[string]string) ([]string, error) {
	ordered := []string{}
	seen := map[string]bool{}
	for _, h := range slices.Sorted(maps.Values(sources)) {
		src, ok := s.records[h]
		if !ok || src == nil {
			return nil, errors.New("UNKNOWN_HANDLE")
		}
		if seen[h] {
			continue
		}
		for _, id := range append(slices.Clone(src.evidence.SourceIDs), h) {
			r, exists := s.records[id]
			if !exists || r == nil || r.discarded {
				return nil, errors.New("UNKNOWN_HANDLE")
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			ordered = append(ordered, id)
			if len(ordered) > 32 {
				return nil, errBudget
			}
		}
	}
	return ordered, nil
}

// Read slices the private immutable table without rerunning SQL. offset is
// zero-based. The host trims or projects these rows before returning a page
// to the model. Rows is the original total, even for a short page.
func (s *NativeSession) Read(handle string, offset, limit int) (NativeEvidence, error) {
	if s == nil {
		return NativeEvidence{}, errors.New("INVALID_SCOPE")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[handle]
	if !ok || r.evidence.Table == nil || r.discarded {
		return NativeEvidence{}, errors.New("UNKNOWN_HANDLE")
	}
	if offset < 0 || offset >= len(r.evidence.Table.Rows) || limit < 1 || limit > maxNativeReadRows {
		return NativeEvidence{}, errors.New("INVALID_PAGE")
	}
	e := r.evidence
	e.SourceIDs = slices.Clone(e.SourceIDs)
	e.Columns = slices.Clone(e.Columns)
	end := min(offset+limit, len(r.evidence.Table.Rows))
	e.Table = &Table{Columns: e.Columns, Types: slices.Clone(r.evidence.Table.Types), Rows: make([][]any, 0, end-offset)}
	for _, row := range r.evidence.Table.Rows[offset:end] {
		e.Table.Rows = append(e.Table.Rows, slices.Clone(row))
	}
	return e, nil
}

// Discard revokes a handle and every result depending on it. Records stay
// accessible in memory only to let the bridge reject stale receipts; they
// cannot enter a new calculation, preview, or successful verification.
func (s *NativeSession) Discard(handle string) error {
	_, err := s.DiscardAffected(handle)
	return err
}

// DiscardAffected revokes a handle and every result depending on it, returning
// all affected handles so callers can drop only dependent verification proofs.
func (s *NativeSession) DiscardAffected(handle string) ([]string, error) {
	if s == nil {
		return nil, errors.New("INVALID_SCOPE")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validNativeHandle(handle) {
		return nil, errors.New("UNKNOWN_HANDLE")
	}
	_, ok := s.records[handle]
	s.invalid[handle] = true
	affected := []string{handle}
	if ok {
		for _, r := range s.records {
			if r.evidence.Handle == handle || slices.Contains(r.parents, handle) {
				r.discarded = true
				if !slices.Contains(affected, r.evidence.Handle) {
					affected = append(affected, r.evidence.Handle)
				}
			}
		}
	}
	return affected, nil
}

var errNativeReference = errors.New("CITATION_MISMATCH")

// Verify binds each placeholder to a real, non-null number from a usable
// receipt, then replays every computed dependency using the remaining useful
// time budget. A discarded ancestor or tampered table makes this fail closed.
var (
	nativeCodeToken      = regexp.MustCompile(`\b\d{6}\.(?:SH|SZ|BJ|TI)\b`)
	nativeIndicatorToken = regexp.MustCompile(`(?i)\b(?:MA|EMA|SMA|BOLL|RSI|KDJ|ATR|VOL)\d{1,3}\b|\b(?:Q[1-4]|H[12])\b|\b(?:10|20|30)cm\b|\bT\+[01]\b`)
	nativeWindowToken    = regexp.MustCompile(`(?:^|[^\d.])(?:3|5|10|15|20|30|60|120|250)(?:个)?(?:日|天|周|交易日|分钟)`)
	nativeDigitSpan      = regexp.MustCompile(`\d+(?:[-/.:]\d+)*`)
)

func stripNativeAllowedLabels(text string) string {
	clean := marker.ReplaceAllString(text, "")
	clean = nativeCodeToken.ReplaceAllString(clean, " ")
	clean = nativeIndicatorToken.ReplaceAllString(clean, " ")
	for {
		next := nativeWindowToken.ReplaceAllString(clean, " ")
		if next == clean {
			break
		}
		clean = next
	}
	return clean
}

func (s *NativeSession) Verify(ctx context.Context, claim NativeClaim) (VerifiedEvidence, error) {
	if s == nil {
		return VerifiedEvidence{}, errors.New("INVALID_SCOPE")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return VerifiedEvidence{}, err
	}
	if len(claim.Evidence) < 1 || len(claim.Evidence) > 16 || !utf8.ValidString(claim.Statement) || len(claim.Statement) > 3000 || strings.TrimSpace(claim.Statement) == "" {
		return VerifiedEvidence{}, fmt.Errorf("%w: statement 非空且 evidence 须为 1–16 条", errNativeReference)
	}
	if alteredNumber.MatchString(claim.Statement) {
		return VerifiedEvidence{}, fmt.Errorf("%w: 占位符 {{n}} 前后不能拼接负号或小数点，正负号取自原单元格", errNativeReference)
	}
	text := claim.Statement
	clean := stripNativeAllowedLabels(text)
	if strings.ContainsAny(clean, "{}") {
		return VerifiedEvidence{}, fmt.Errorf("%w: statement 中存在非法花括号占位符，仅允许 {{1}}..{{N}}", errNativeReference)
	}
	if strings.IndexFunc(clean, unicode.IsDigit) >= 0 {
		bad := nativeDigitSpan.FindString(clean)
		return VerifiedEvidence{}, fmt.Errorf("%w: statement 中存在未用 {{n}} 绑定的数字或日期 %q（除证券/板块代码及 MA20/5日/Q3 等指标窗口名外，所有统计数值与具体日期均须用 {{n}} 绑定或改为文字描述）", errNativeReference, bad)
	}
	used := map[int]bool{}
	for _, m := range marker.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[1])
		if n > len(claim.Evidence) {
			return VerifiedEvidence{}, fmt.Errorf("%w: 占位符 {{%d}} 超出 evidence 长度 %d", errNativeReference, n, len(claim.Evidence))
		}
		used[n] = true
	}
	verified := map[string]bool{}
	verifiedCount := 0
	out := VerifiedEvidence{Statement: text, Evidence: []VerifiedReference{}, Handles: []string{}, SourceIDs: []string{}}
	for i, ref := range claim.Evidence {
		n := i + 1
		r, ok := s.records[ref.Handle]
		if !used[n] {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 未在 statement 中使用 {{%d}}", errNativeReference, i, n)
		}
		if r == nil || !ok || r.discarded || r.evidence.Table == nil {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 句柄 %q 不存在或已舍弃", errNativeReference, i, ref.Handle)
		}
		if ref.Row < 0 || ref.Row >= len(r.evidence.Table.Rows) {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 行号 %d 越界（共 %d 行，0起始）", errNativeReference, i, ref.Row, len(r.evidence.Table.Rows))
		}
		col := slices.Index(r.evidence.Table.Columns, ref.Col)
		if col < 0 || col >= len(r.evidence.Table.Rows[ref.Row]) {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 列 %q 不存在，可用列 %v", errNativeReference, i, ref.Col, r.evidence.Table.Columns)
		}
		actual, _, number := nativeNumeric(r.evidence.Table.Rows[ref.Row][col])
		if !number || len(ref.Value) == 0 || len(ref.Value) > 64 {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 列 %q 第 %d 行不是有效数值", errNativeReference, i, ref.Col, ref.Row)
		}
		if err := s.verifyChain(ctx, ref.Handle, verified, &verifiedCount); err != nil {
			switch {
			case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
				return VerifiedEvidence{}, err
			case errors.Is(err, errBudget):
				return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 句柄 %q 复核超出计算预算或次数上限，请减少计算或舍弃未用结果", errBudget, i, ref.Handle)
			case errors.Is(err, errUnavailable):
				return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 句柄 %q 隔离计算环境不可用，无法完成复核", errUnavailable, i, ref.Handle)
			default:
				return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 句柄 %q 重放校验未通过", errNativeReference, i, ref.Handle)
			}
		}
		a, ok := new(big.Rat).SetString(actual)
		if !ok {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 单元格数值无法解析", errNativeReference, i)
		}
		if b, ok := parseNativeDecimal(ref.Value); !ok || a.Cmp(b) != 0 {
			return VerifiedEvidence{}, fmt.Errorf("%w: evidence[%d] 传入 value 与单元格原值不符，请用 read_native_result 核对精确原值", errNativeReference, i)
		}
		text = strings.ReplaceAll(text, fmt.Sprintf("{{%d}}", n), actual)
		out.Evidence = append(out.Evidence, VerifiedReference{Handle: ref.Handle, Row: ref.Row, Col: ref.Col, Value: actual})
		if !slices.Contains(out.Handles, ref.Handle) {
			out.Handles = append(out.Handles, ref.Handle)
		}
		for _, src := range r.evidence.SourceIDs {
			if !slices.Contains(out.SourceIDs, src) {
				out.SourceIDs = append(out.SourceIDs, src)
			}
		}
	}
	out.BoundStatement = text
	out.Replayed = verifiedCount
	return out, nil
}

// numeric returns the precise cell text and whether this is a supported
// numeric scalar (or non-finite value). Do not interpret numeric strings or bools.
func nativeNumeric(v any) (string, bool, bool) {
	switch n := v.(type) {
	case json.Number:
		if len(n.String()) > 64 {
			return "", false, false
		}
		r, ok := parseNativeDecimal(n.String())
		if !ok {
			return "", false, false
		}
		f, _ := r.Float64()
		return n.String(), math.IsInf(f, 0) || math.IsNaN(f), true
	case int64:
		return strconv.FormatInt(n, 10), false, true
	case float64:
		if math.IsInf(n, 0) || math.IsNaN(n) {
			return "", true, true
		}
		if math.Trunc(n) == n {
			return strconv.FormatFloat(n, 'f', 0, 64), false, true
		}
		return strconv.FormatFloat(n, 'g', -1, 64), false, true
	}
	return "", false, false
}

func nativeFloat(v any) (float64, bool, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(n.String(), 64)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0), err == nil
	case int64:
		return float64(n), true, true
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0), true
	}
	return 0, false, false
}

func parseNativeDecimal(s string) (*big.Rat, bool) {
	if len(s) == 0 || len(s) > 64 {
		return nil, false
	}
	i := 0
	if s[i] == '-' {
		i++
	}
	start := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == start {
		return nil, false
	}
	if i < len(s) && s[i] == '.' {
		i++
		start = i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return nil, false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		start = i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return nil, false
		}
		exponent, err := strconv.ParseUint(strings.TrimLeft(s[start:i], "0"), 10, 16)
		if len(strings.TrimLeft(s[start:i], "0")) > 0 && (err != nil || exponent > 400) {
			return nil, false
		}
	}
	if i != len(s) {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

func (s *NativeSession) verifyChain(ctx context.Context, handle string, verified map[string]bool, count *int) error {
	r, ok := s.records[handle]
	if !ok || r.discarded || r.evidence.Handle != handle || !validNativeTable(*r.evidence.Table) {
		return errNativeReference
	}
	if r.query == nil {
		// Native JSON tables are authorization inputs, not replayable claims.
		if r.evidence.Replayed == 0 && len(r.parents) == 0 && len(r.sources) == 0 {
			return nil
		}
		return errNativeReference
	}
	if verified[handle] {
		return nil
	}
	if *count >= 12 {
		return errBudget
	}
	for _, parent := range r.parents {
		if err := s.verifyChain(ctx, parent, verified, count); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.remaining <= 0 {
		return errBudget
	}
	if len(r.sources) < 1 || len(r.sources) > 4 || len(r.parents) > 32 || len(r.query.Inputs) != len(r.sources) || !validNativeQuery(*r.query) {
		return errNativeReference
	}
	in := Calculation{SQL: r.query.SQL, Params: cloneParams(r.query.Params), Inputs: map[string]Table{}, RequireData: true}
	for _, a := range r.query.Inputs {
		h, ok := r.sources[a.Name]
		src, exists := s.records[h]
		if !ok || !exists || src.discarded || src.evidence.Table == nil || !validNativeTable(*src.evidence.Table) {
			return errNativeReference
		}
		in.Inputs[a.Name] = cloneNativeTable(*src.evidence.Table)
	}
	if !validNativeTable(*r.evidence.Table) || r.evidence.Rows != len(r.evidence.Table.Rows) || !slices.Equal(r.evidence.Columns, r.evidence.Table.Columns) || r.evidence.AsOf != s.at.Format(time.RFC3339Nano) || !slices.Equal(r.evidence.SourceIDs, r.parents) {
		return errNativeReference
	}
	start := time.Now()
	defer func() { s.remaining -= time.Since(start) }()
	out, err := s.run(ctx, in, min(s.remaining, workerLimit))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errBudget) {
			return errBudget
		}
		if errors.Is(err, errUnavailable) {
			return errUnavailable
		}
		return errNativeReference
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if out.Error == errBudget.Error() {
		return errBudget
	}
	if out.Error == errUnavailable.Error() {
		return errUnavailable
	}
	if out.Error != "" || !validNativeTable(out.Table) || !reflectNativeEqual(r.evidence.Table, &out.Table) {
		return errNativeReference
	}
	if out.Engine != r.engine {
		return errNativeReference
	}
	verified[handle] = true
	*count++
	return nil
}

func validNativeQuery(q NativeQuery) bool {
	return len(q.Inputs) >= 1 && len(q.Inputs) <= 4 && len(q.Params) <= maxNativeArgs && len(q.SQL) <= maxNativeSQLBytes
}

func cloneParamsMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneParams(params []any) []any {
	out := make([]any, len(params))
	copy(out, params)
	return out
}

func reflectNativeEqual(a, b *Table) bool {
	return a != nil && b != nil && len(a.Rows) == len(b.Rows) && slices.Equal(a.Columns, b.Columns) && slices.Equal(a.Types, b.Types) && reflect.DeepEqual(a.Rows, b.Rows)
}

func typedNativeTable(t Table) bool {
	if len(t.Columns) == 0 || len(t.Columns) != len(t.Types) {
		return false
	}
	for _, row := range t.Rows {
		if len(row) != len(t.Types) {
			return false
		}
		for i, v := range row {
			if v == nil {
				continue
			}
			switch t.Types[i] {
			case "VARCHAR":
				if _, ok := v.(string); !ok {
					return false
				}
			case "BOOLEAN":
				if _, ok := v.(bool); !ok {
					return false
				}
			case "BIGINT":
				switch n := v.(type) {
				case int64:
				case json.Number:
					if _, err := n.Int64(); err != nil {
						return false
					}
				default:
					return false
				}
			case "DOUBLE":
				switch n := v.(type) {
				case float64:
					if math.IsInf(n, 0) || math.IsNaN(n) {
						return false
					}
				case json.Number:
					if _, err := n.Float64(); err != nil {
						return false
					}
				default:
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func cloneNativeTable(t Table) Table {
	out := Table{Columns: slices.Clone(t.Columns), Types: slices.Clone(t.Types), Rows: make([][]any, len(t.Rows))}
	for i, row := range t.Rows {
		out.Rows[i] = slices.Clone(row)
	}
	return out
}

func validNativeTable(t Table) bool {
	if len(t.Columns) == 0 || len(t.Columns) > 48 || len(t.Columns) != len(t.Types) || len(t.Rows) > 60000 {
		return false
	}
	seen := map[string]bool{}
	for i, col := range t.Columns {
		if !identifier.MatchString(col) || seen[col] || !slices.Contains([]string{"BIGINT", "DOUBLE", "VARCHAR", "BOOLEAN"}, t.Types[i]) {
			return false
		}
		seen[col] = true
	}
	for _, row := range t.Rows {
		if len(row) != len(t.Types) {
			return false
		}
		for i, v := range row {
			if v == nil {
				continue
			}
			switch t.Types[i] {
			case "BIGINT":
				switch n := v.(type) {
				case int64:
				case json.Number:
					if strings.ContainsAny(n.String(), ".eE") {
						return false
					}
					if _, err := n.Int64(); err != nil {
						return false
					}
				case float64:
					if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < math.MinInt64 || n >= float64(math.MaxInt64) {
						return false
					}
				default:
					return false
				}
			case "DOUBLE":
				f, finite, ok := nativeFloat(v)
				if !ok || !finite || math.IsNaN(f) || math.IsInf(f, 0) {
					return false
				}
			case "VARCHAR":
				if _, ok := v.(string); !ok {
					return false
				}
			case "BOOLEAN":
				if _, ok := v.(bool); !ok {
					return false
				}
			}
		}
	}
	return true
}

func nativeJSONTable(raw json.RawMessage) (Table, error) {
	invalid := errors.New("INVALID_TABLE")
	if len(raw) == 0 || len(raw) > maxNativePayload || !utf8.Valid(raw) || !json.Valid(raw) || !uniqueJSONKeys(raw) {
		return Table{}, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return Table{}, invalid
	}
	// Recognize common result containers without executing content or
	// treating names, URLs or arbitrary nested objects as SQL lookups.
	for i := 0; i < 4; i++ {
		m, ok := root.(map[string]any)
		if !ok {
			break
		}
		if _, found := m["rows"]; found {
			break
		}
		var next any
		for _, key := range []string{"table", "data", "results"} {
			candidate, ok := m[key]
			if !ok || candidate == nil {
				continue
			}
			if results, ok := candidate.([]any); ok && key == "results" {
				if len(results) != 1 {
					return Table{}, invalid
				}
				candidate = results[0]
			}
			next = candidate
			break
		}
		if next == nil {
			break
		}
		root = next
	}
	columns := []string{}
	var rows []any
	hasDeclaredColumns := false
	switch v := root.(type) {
	case []any:
		if len(v) == 0 {
			return Table{Columns: []string{}, Types: []string{}, Rows: [][]any{}}, nil
		}
		first, ok := v[0].(map[string]any)
		if !ok || (len(first) == 0 && len(v) > 1) {
			return Table{}, invalid
		}
		if len(first) == 0 {
			return Table{Columns: []string{}, Types: []string{}, Rows: [][]any{}}, nil
		}
		for name := range first {
			columns = append(columns, strings.ToLower(name))
		}
		slices.Sort(columns)
		rows = v
	case map[string]any:
		_, hasDeclaredColumns = v["columns"]
		if cols, ok := v["columns"].([]any); ok {
			for _, col := range cols {
				switch c := col.(type) {
				case string:
					columns = append(columns, strings.ToLower(c))
				case map[string]any:
					name, ok := c["name"].(string)
					if !ok {
						return Table{}, invalid
					}
					columns = append(columns, strings.ToLower(name))
				default:
					return Table{}, invalid
				}
			}
		}
		rawRows, ok := v["rows"].([]any)
		if !ok {
			return Table{}, invalid
		}
		rows = rawRows
	default:
		return Table{}, invalid
	}
	seen := map[string]bool{}
	for _, col := range columns {
		if !identifier.MatchString(col) || seen[col] {
			return Table{}, invalid
		}
		seen[col] = true
	}
	if len(columns) > 48 {
		return Table{}, invalid
	}
	table := Table{Columns: columns, Types: make([]string, len(columns)), Rows: make([][]any, 0, len(rows))}
	allInt := make([]bool, len(columns))
	for i := range allInt {
		allInt[i] = true
	}
	if len(rows) > maxNativeInputRows {
		return Table{}, errBudget
	}
	for _, value := range rows {
		var row []any
		if m, ok := value.(map[string]any); ok {
			if hasDeclaredColumns {
				return Table{}, invalid
			}
			normalized := make(map[string]any, len(m))
			for k, v := range m {
				key := strings.ToLower(k)
				if !identifier.MatchString(key) {
					return Table{}, invalid
				}
				if _, exists := normalized[key]; exists {
					return Table{}, invalid
				}
				normalized[key] = v
			}
			if len(columns) == 0 {
				for k := range normalized {
					columns = append(columns, k)
				}
				slices.Sort(columns)
				table.Columns = columns
				table.Types = make([]string, len(columns))
				allInt = make([]bool, len(columns))
				for i := range allInt {
					allInt[i] = true
				}
			}
			if len(normalized) != len(columns) {
				return Table{}, invalid
			}
			row = make([]any, len(columns))
			for i, k := range columns {
				row[i], ok = normalized[k]
				if !ok {
					return Table{}, invalid
				}
			}
		} else {
			row, ok = value.([]any)
			if !ok || len(row) != len(columns) {
				return Table{}, invalid
			}
		}
		for i, x := range row {
			switch n := x.(type) {
			case nil:
			case string, bool:
				allInt[i] = false
			case json.Number:
				fraction := strings.ContainsAny(n.String(), ".eE")
				k, err := n.Int64()
				if err == nil && !fraction {
					row[i] = k
					break
				}
				f, err := n.Float64()
				if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
					return Table{}, invalid
				}
				row[i] = f
				allInt[i] = false
			default:
				return Table{}, invalid
			}
		}
		table.Rows = append(table.Rows, row)
	}
	// Pick one input type per column. Mixed types are text; plain integer
	// counts retain exact int64 (not a float round-trip) for arithmetic.
	for i := range columns {
		var hasString, hasBool, hasNum bool
		for _, row := range table.Rows {
			switch row[i].(type) {
			case string:
				hasString = true
			case bool:
				hasBool = true
			case int64, float64:
				hasNum = true
			}
		}
		if hasString || (!hasNum && !hasBool) || (hasNum && hasBool) {
			table.Types[i] = "VARCHAR"
			for _, row := range table.Rows {
				switch c := row[i].(type) {
				case bool:
					row[i] = strconv.FormatBool(c)
				case int64:
					row[i] = strconv.FormatInt(c, 10)
				case float64:
					row[i] = strconv.FormatFloat(c, 'g', -1, 64)
				}
			}
		} else if hasBool {
			table.Types[i] = "BOOLEAN"
		} else if allInt[i] {
			table.Types[i] = "BIGINT"
		} else {
			table.Types[i] = "DOUBLE"
		}
	}
	if len(table.Columns) == 0 && len(table.Rows) > 0 {
		return Table{}, invalid
	}
	if len(table.Rows) == 0 {
		if cols, ok := root.(map[string]any)["columns"].([]any); ok {
			for _, col := range cols {
				name, ok := col.(string)
				if !ok || !identifier.MatchString(name) {
					return Table{}, invalid
				}
				columns = append(columns, strings.ToLower(name))
			}
			table.Columns = columns
			table.Types = make([]string, len(columns))
			if len(columns) == 0 {
				return Table{Columns: []string{}, Types: []string{}, Rows: [][]any{}}, nil
			}
		}
	}
	for _, col := range table.Columns {
		if col == "_" {
			return Table{}, invalid
		}
	}
	return table, nil
}

func uniqueJSONKeys(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var keys func() bool
	keys = func() bool {
		token, err := dec.Token()
		if err != nil {
			return false
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return true
		}
		closing := json.Delim(']')
		seen := map[string]bool{}
		if delim == '{' {
			closing = '}'
		} else if delim != '[' {
			return false
		}
		for dec.More() {
			if delim == '{' {
				token, err := dec.Token()
				key, ok := token.(string)
				if err != nil || !ok || seen[key] {
					return false
				}
				seen[key] = true
			}
			if !keys() {
				return false
			}
		}
		// Consume the actual delimiter token, not one of the values.
		token, err = dec.Token()
		delim, ok = token.(json.Delim)
		return err == nil && ok && delim == closing
	}
	if !keys() {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}
