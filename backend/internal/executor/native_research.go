package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
)

// nativeResearchPrompt is optional tool guidance, not a requirement to invent
// calculations. The caller retains its original task and submit contract.
const nativeResearchPrompt = `无计算需要时直接按原流程提交，不必凑算。要对本轮已授权证券行情或财务表计算、对照或找反例，先用实际提供的原工具取 rows，再用 analyze_native 的 inputs:[{name:"bars",handle:"n_..."}]、单条只读 SQL、params、purpose 在隔离引擎中计算。工具只返回句柄、行列摘要和少量预览；可 read_native_result 分页看输出后分步计算。筛除缺值，按口径复算单位精度，不补造数字。
有计算结果时，重要数值结论用 verify_research 复核：statement 用 {{1}} 等引用每个非空数值，evidence 逐项给出实际计算 handle、0 起始 row、col、精确原数值。未采用的计算用 discard_research 明确舍弃，再走原提交。验证失败或结果被更新计算取代时先修正或弃用；不要以舍弃代替验证重要结论。保留来源、缺省、范围和反例，不把相关当因果。
采用计算时，把返回的 bound_statement 作为独立一句原样放在相应结论理由或摘要，用中文句号分隔。写清指标含义，不要放句柄。`

type citedStatementsKey struct{}

func (s *nativeState) nativeBoundStatements() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	statements := make([]string, 0, len(s.proofs))
	for statement, proof := range s.proofs {
		if len(proof) > 0 && strings.TrimSpace(statement) != "" && utf8.RuneCountInString(statement) <= 240 {
			statements = append(statements, statement)
		}
	}
	sort.Strings(statements)
	return statements
}

func citedNativeStatements(ctx context.Context, texts ...string) []string {
	if ctx == nil || ctx.Err() != nil {
		return nil
	}
	statements, _ := ctx.Value(citedStatementsKey{}).([]string)
	var matched []string
	for _, statement := range statements {
		if statement == "" {
			continue
		}
		if strings.IndexFunc(statement, unicode.IsLetter) < 0 {
			continue
		}
		for _, text := range texts {
			// Do not match a shorter number inside a different assertion.
			if slices.ContainsFunc(strings.FieldsFunc(text, func(r rune) bool {
				return strings.ContainsRune("。！？；\n", r)
			}), func(sentence string) bool {
				return strings.TrimSpace(sentence) == strings.TrimRight(strings.TrimSpace(statement), "。！？；")
			}) {
				matched = append(matched, statement)
				if len(matched) == 8 {
					return matched
				}
				break
			}
		}
	}
	return matched
}

// Only reviewed, turn-scoped source adapters are captured after the original
// invocation and its policy checks succeed. Memory, notifications, account
// or portfolio facts, write actions, projections, and submissions never enter.
var nativeSources = map[string]struct{}{
	"read_review_quotes@sector-review.v1":        {},
	"discover_sector_stocks@sector-discovery.v3": {},
	"read_sector_peers@sector-peers.v1":          {},
	"read_sector_history@sector-history.v1":      {},
	"read_instrument_bars@v1":                    {}, "read_market_bars@v1": {},
	"read_index_daily_bars@v1": {}, "read_index_history@v1": {}, "read_index_intraday@v1": {},
	"read_market_breadth@v1": {}, "read_market_funds@v1": {}, "read_sector_digest@v1": {},
	"read_sector_boards@v1": {}, "read_sector_rows@v1": {}, "read_sector_detail@v1": {},
	"read_board_members@v1": {}, "read_sector_members@v1": {},
	"read_financials@v1": {}, "read_valuation@v1": {},
	"query_fundamentals@sector-finance.v2": {}, "query_fundamentals@value.v2": {},
	"query_disclosures@disclosures.v2": {}, "query_commodity@commodity.v1": {},
	"read_watch_intraday@v1": {}, "read_watch_valuation@v1": {},
	"read_watch_financials@v1": {}, "read_watch_industry@v1": {},
	"read_watch_panel@read_watch_panel@v1":           {},
	"read_instrument_bars@read_instrument_bars@v1":   {},
	"read_watch_intraday@read_watch_intraday@v1":     {},
	"read_watch_valuation@read_watch_valuation@v1":   {},
	"read_watch_financials@read_watch_financials@v1": {},
	"read_watch_industry@read_watch_industry@v1":     {},
	"read_board_members@sector-daily.v2":             {}, "read_board_members@sector-daily.v3": {},
	"read_board_members@sector-daily.v4":    {},
	"read_board_members@sector-intraday.v1": {}, "read_board_members@sector-intraday.v2": {},
	"read_entry_research@entry-research.v1":  {},
	"read_market_bars@market.frozen-bars.v2": {},
	"query_market@research.v1":               {},
}

func nativeSourceAllowed(t llm.RegisteredTool) bool {
	if (t.Kind != "" && t.Kind != llm.ToolKindEvidence) || t.Handler == nil || t.Version == "" {
		return false
	}
	_, ok := nativeSources[t.Spec.Name+"@"+t.Version]
	return ok
}

func nativeActionName(name string) bool {
	switch name {
	case "analyze_native", "read_native_result", "verify_research", "discard_research":
		return true
	}
	return false
}

func nativeSubmitName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "submit_research" || strings.HasPrefix(lower, "submit_") || strings.HasSuffix(lower, "_submission")
}

type nativeState struct {
	mu      sync.Mutex
	session *research.NativeSession
	sources map[string]nativeSourceRef
	outputs map[string]nativeOutputRef
	proofs  map[string][]research.VerifiedReference
	discard map[string]bool
	tables  []map[string]any
	studies studySources
}

type nativeSourceRef struct{ tool string }
type nativeOutputRef struct{ purpose string }

func (s *nativeState) verify(ctx context.Context, claim research.NativeClaim) (research.VerifiedEvidence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return research.VerifiedEvidence{}, err
	}
	out, err := s.session.Verify(ctx, claim)
	if err != nil {
		return research.VerifiedEvidence{}, err
	}
	if len(out.Handles) < 1 || out.Replayed < 1 || out.BoundStatement == "" {
		return research.VerifiedEvidence{}, errors.New("NATIVE_VERIFY_UNCONFIRMED")
	}
	for _, h := range out.Handles {
		if _, ok := s.outputs[h]; !ok || s.discard[h] {
			return research.VerifiedEvidence{}, errors.New("NATIVE_VERIFY_UNCONFIRMED")
		}
	}
	s.proofs[out.BoundStatement] = out.Evidence
	return out, nil
}

func (s *nativeState) discardOutput(ctx context.Context, handle string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.outputs[handle]; !ok {
		return errors.New("NATIVE_DISCARD_INVALID: 只可舍弃本轮计算结果")
	}
	s.discard[handle] = true
	clear(s.proofs)
	return s.session.Discard(handle)
}

func (s *nativeState) protect(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for h := range s.outputs {
		if s.discard[h] {
			continue
		}
		found := false
		for _, proof := range s.proofs {
			for _, ev := range proof {
				if ev.Handle == h {
					found = true
				}
			}
		}
		if !found {
			return errors.New("NATIVE_FOLLOWUP_REQUIRED: 已取得计算结果，须先 verify_research 检验数值结论，或 discard_research 舍弃不用的结果，再走原提交")
		}
	}
	return nil
}

func decodeNativeJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var rest any
	if err := dec.Decode(&rest); err != io.EOF {
		return errors.New("NATIVE_UNEXPECTED_JSON")
	}
	return nil
}

// NativeEvidence.Rows is the full row count, even on a short page. Read has
// already sliced its page. Run supplies the complete table for the preview.
func nativePublicEvidence(e research.NativeEvidence, offset, limit int) (map[string]any, error) {
	if e.Table == nil || offset < 0 || offset >= e.Rows || limit < 1 || len(e.Table.Columns) != len(e.Columns) || len(e.Table.Types) != len(e.Columns) || len(e.Table.Rows) > e.Rows {
		return nil, errors.New("NATIVE_READ_INVALID")
	}
	if offset+len(e.Table.Rows) > e.Rows {
		return nil, errors.New("NATIVE_READ_INVALID")
	}
	n := min(limit, len(e.Table.Rows))
	end := offset + n
	rows := make([][]any, 0, n)
	for _, row := range e.Table.Rows[:n] {
		if len(row) != len(e.Columns) {
			return nil, errors.New("NATIVE_TABLE_INVALID")
		}
		rows = append(rows, row)
	}
	return map[string]any{"handle": e.Handle, "as_of": e.AsOf, "rows": e.Rows, "columns": e.Columns, "offset": offset, "next_offset": end, "truncated": end < e.Rows, "preview": rows}, nil
}

func nativeStr() any { return map[string]any{"type": "string"} }
func nativeInt(lo, hi int) any {
	return map[string]any{"type": "integer", "minimum": lo, "maximum": hi}
}
func nativeResearchSchema(p map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}
}

func nativeTools(s *nativeState) []llm.RegisteredTool {
	return []llm.RegisteredTool{
		{Kind: llm.ToolKindAction, Version: "native-compute.v1", Spec: llm.ToolSpec{Name: "analyze_native", Description: "只读隔离 SQL：inputs 绑定本轮授权表格句柄，返回新句柄、行数和少量预览；不会写数据库。", Parameters: nativeResearchSchema(map[string]any{
			"inputs": map[string]any{"type": "array", "minItems": 1, "maxItems": 4, "items": nativeResearchSchema(map[string]any{"name": nativeStr(), "handle": nativeStr()}, "name", "handle")},
			"sql":    nativeStr(), "params": map[string]any{"type": "array"}, "purpose": nativeStr(),
		}, "inputs", "sql", "purpose")}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var req research.NativeQuery
			if decodeNativeJSON(raw, &req) != nil {
				return nil, errors.New("NATIVE_QUERY_INVALID")
			}
			out, err := s.session.Run(ctx, req)
			if err != nil {
				return nil, err
			}
			// A successful search with no matches has no numeric cell to bind.
			// Do not leave an invisible, unverifiable output blocking submission.
			if out.Rows == 0 {
				if err := s.session.Discard(out.Handle); err != nil {
					return nil, err
				}
				return map[string]any{"rows": 0, "columns": out.Columns, "preview": [][]any{}, "status": "empty", "note": "当前条件未匹配样本，不能据此证明假设成立。可改变条件或说明局限。"}, nil
			}
			s.mu.Lock()
			s.outputs[out.Handle] = nativeOutputRef{purpose: req.Purpose}
			s.mu.Unlock()
			return nativePublicEvidence(out, 0, 6)
		}},
		{Kind: llm.ToolKindAction, Version: "native-result.v1", Spec: llm.ToolSpec{Name: "read_native_result", Description: "分页读本轮授权源表或计算输出（0 起始 offset，最多 24 行）；handle 留空可列本轮可用源表目录。", Parameters: nativeResearchSchema(map[string]any{"handle": nativeStr(), "offset": nativeInt(0, 299999), "limit": nativeInt(1, 24)})}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var a struct {
				Handle string `json:"handle"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			a.Limit = 12
			if decodeNativeJSON(raw, &a) != nil || a.Offset < 0 || a.Limit < 1 || a.Limit > 24 {
				return nil, errors.New("NATIVE_READ_INVALID")
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			s.mu.Lock()
			if a.Handle == "" {
				start := min(a.Offset, len(s.tables))
				end := min(len(s.tables), start+min(a.Limit, 12))
				tables := append([]map[string]any(nil), s.tables[start:end]...)
				truncated := end < len(s.tables)
				s.mu.Unlock()
				return map[string]any{"tables": tables, "offset": start, "next_offset": end, "truncated": truncated}, nil
			}
			_, output := s.outputs[a.Handle]
			origin, source := s.sources[a.Handle]
			discarded := s.discard[a.Handle]
			s.mu.Unlock()
			if (!output && !source) || discarded {
				return nil, errors.New("NATIVE_HANDLE_UNAVAILABLE")
			}
			out, err := s.session.Read(a.Handle, a.Offset, a.Limit)
			if err != nil {
				return nil, err
			}
			page, err := nativePublicEvidence(out, a.Offset, a.Limit)
			if err == nil && source && origin.tool == "read_market_bars" {
				if col := slices.Index(out.Columns, "ref"); col >= 0 {
					var refs []string
					for _, row := range out.Table.Rows {
						if ref, ok := row[col].(string); ok && ref != "" {
							refs = append(refs, ref)
						}
					}
					page["refs"] = refs
				}
			}
			return page, err
		}},
		{Kind: llm.ToolKindAction, Version: "native-verify.v1", Spec: llm.ToolSpec{Name: "verify_research", Description: "复核数值结论：statement 中除标准证券/板块代码（如 000063.SZ）外的所有数字与日期必须用 {{1}} 等占位符绑定，不可写裸数字；evidence 逐条给实际计算输出的 handle、0起始row、col、精确原数值。若不需要引用该计算表，可调用 discard_research 舍弃后再提交。", Parameters: nativeResearchSchema(map[string]any{"statement": nativeStr(), "evidence": map[string]any{"type": "array", "minItems": 1, "maxItems": 16, "items": nativeResearchSchema(map[string]any{"handle": nativeStr(), "row": nativeInt(0, 299999), "col": nativeStr(), "value": nativeStr()}, "handle", "row", "col", "value")}}, "statement", "evidence")}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var claim research.NativeClaim
			if decodeNativeJSON(raw, &claim) != nil {
				return nil, errors.New("NATIVE_CLAIM_INVALID")
			}
			return s.verify(ctx, claim)
		}},
		{Kind: llm.ToolKindAction, Version: "native-discard.v1", Spec: llm.ToolSpec{Name: "discard_research", Description: "显式舍弃不用的计算结果（含依赖）用于本次原提交，不等同验证，不删除原始数据。若依赖已核结论须修正或弃用相关结论。", Parameters: nativeResearchSchema(map[string]any{"handle": nativeStr(), "reason": nativeStr()}, "handle", "reason")}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var a struct {
				Handle, Reason string
			}
			if decodeNativeJSON(raw, &a) != nil || a.Handle == "" || strings.TrimSpace(a.Reason) == "" || len(a.Reason) > 400 {
				return nil, errors.New("NATIVE_DISCARD_INVALID")
			}
			if err := s.discardOutput(ctx, a.Handle); err != nil {
				return nil, err
			}
			return map[string]any{"handle": a.Handle, "status": "discarded_for_submission", "source_unchanged": true}, nil
		}},
	}
}

// Planned stages expose only their own frozen reads and the actions actually
// registered for this session. Never infer read permission from a tool name.
func plannedResearch(base, reads []llm.RegisteredTool, cutoff time.Time, opts *llm.LoopOptions) ([]llm.RegisteredTool, bool) {
	tools := slices.Clone(base)
	for _, t := range reads {
		if t.Handler != nil && t.FrozenProjection && (t.Kind == "" || t.Kind == llm.ToolKindEvidence) && !nativeActionName(t.Spec.Name) && !isNativeSubmission(t) {
			tools = append(tools, t)
		}
	}
	before := len(tools)
	tools = withNativeResearch(tools, cutoff, opts)
	opts.PlanResearchTools = nil
	for _, t := range tools[len(base):] {
		opts.PlanResearchTools = append(opts.PlanResearchTools, t.Spec.Name)
	}
	return tools, len(tools) > before
}

// withNativeResearch returns THIS invocation's original tools, its guarded
// original submit tools, and the four research tools. Call after opts is
// initialized: supply &opts and keep its Invoke (this wraps it exactly once).
// Only an original successful source response is captured, after both the
// original middleware and its audit/path checks; non-whitelisted responses are
// left unchanged. Direct Handler calls are fine for the new tools only; with a
// non-nil opts.Invoke the loop dispatches every tool through the wrapped one.
func withNativeResearch(tools []llm.RegisteredTool, asOf time.Time, opts *llm.LoopOptions) []llm.RegisteredTool {
	result := append([]llm.RegisteredTool(nil), tools...)
	if opts == nil {
		return result
	}
	// The enclosing research task supplies a fresh result slice for each actual
	// model invocation. Do not derive a scope, grant, or verification from a
	// different slice merely because it shares a name or timestamp.
	if asOf.IsZero() || asOf.After(time.Now()) {
		return result
	}
	allowed := make([]llm.RegisteredTool, 0, len(result))
	for _, t := range result {
		if nativeSourceAllowed(t) {
			allowed = append(allowed, t)
		}
	}
	if len(allowed) == 0 {
		return result
	}
	// Only evidence handlers defined by the host (with any existing policy /
	// EvidenceHook) qualify; we never borrow raw SQL, memory or write grants.
	session, err := research.NewNativeSession(research.Scope{At: asOf})
	if err != nil {
		return result
	}
	s := &nativeState{session: session, sources: map[string]nativeSourceRef{}, outputs: map[string]nativeOutputRef{}, proofs: map[string][]research.VerifiedReference{}, discard: map[string]bool{}}
	original := opts.Invoke
	submit := map[string]bool{}
	for _, t := range result {
		if isNativeSubmission(t) {
			submit[t.Spec.Name+"@"+t.Version] = true
		}
	}
	pinned := s
	opts.Invoke = func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		if nativeActionName(tool.Spec.Name) {
			for _, t := range result {
				if t.Spec.Name == tool.Spec.Name && t.Version == tool.Version {
					return t.Handler(ctx, args)
				}
			}
			return nil, errors.New("tool unavailable")
		}
		if submit[tool.Spec.Name+"@"+tool.Version] {
			if err := pinned.protect(ctx); err != nil {
				return nil, err
			}
			ctx = context.WithValue(ctx, citedStatementsKey{}, pinned.nativeBoundStatements())
			pinned.mu.Lock()
			windows := maps.Clone(pinned.studies)
			pinned.mu.Unlock()
			if len(windows) > 0 {
				ctx = context.WithValue(ctx, studySourceKey{}, windows)
			}
		}
		var out any
		var err error
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if original != nil {
			out, err = original(ctx, tool, args)
		} else if tool.Handler != nil {
			out, err = tool.Handler(ctx, args)
		} else {
			return nil, errors.New("tool unavailable")
		}
		if err != nil {
			return nil, err
		}
		for _, t := range allowed {
			if !nativeSourceAllowed(t) || tool.Spec.Name != t.Spec.Name || tool.Version != t.Version {
				continue
			}
			// Only capture the response of the original approved invocation.
			// Return a fresh model-facing JSON object; do not append to the
			// original map (which may be a cache-owned object) or trust a
			// model/source-supplied native_tables field. Typed EvidenceResult
			// and json.RawMessage envelopes are handled by this same copy.
			if modelOut, ok := pinned.captureModel(ctx, t.Spec.Name, out); ok {
				out = modelOut
			} else if _, full := out.(discoveryTable); full {
				return nil, errors.New("授权个股表未能完整载入，请改为分页探索，不得将分页视作全部样本")
			} else if t.Version == "market.frozen-bars.v2" || t.Version == "sector-history.v1" {
				var sample struct {
					Rows []json.RawMessage `json:"rows"`
				}
				if json.Unmarshal(mustNativeJSON(out), &sample) != nil || len(sample.Rows) > 6 {
					return nil, errors.New("历史样本未能完整载入，请缩小时间范围或减少标的")
				}
			}
			break
		}
		return out, nil
	}
	for i := range result {
		if !submit[result[i].Spec.Name+"@"+result[i].Version] {
			continue
		}
		originalHandler := result[i].Handler
		if originalHandler == nil {
			continue
		}
		result[i].Handler = func(ctx context.Context, raw json.RawMessage) (any, error) {
			if err := pinned.protect(ctx); err != nil {
				return nil, err
			}
			return originalHandler(ctx, raw)
		}
	}
	// Native tools use normal Handler calls in both Invoke and direct modes.
	// Their private state remains inside THIS returned tool slice.
	result = append(result, nativeTools(s)...)
	return result
}

func isNativeSubmission(t llm.RegisteredTool) bool {
	return t.Handler != nil && (t.Kind == llm.ToolKindSubmit || t.Kind == "" && nativeSubmitName(t.Spec.Name))
}

// captureModel makes a separate serialized response for the waiting model.
// EvidenceHook's replay result is json.RawMessage; fresh evidence is usually
// any typed/map value. Neither is mutated. A typed map is recursively schema
// checked by encoding/json, so handlers and caches retain their original data.
// We do not send the preview rows here; read_native_result controls that budget.
func (s *nativeState) captureModel(ctx context.Context, tool string, out any) (any, bool) {
	full, universe := out.(discoveryTable)
	if universe {
		out = map[string]any{"total": full.meta.Total, "universe": true}
	}
	raw, err := json.Marshal(out)
	if err != nil || out == nil || len(raw) > 256<<10 {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	if universe {
		raw = full.rows
	}
	if tool == "read_board_members" {
		projected, _ := nativeSectorMembers(raw)
		raw = projected
	}
	if tool == "query_fundamentals" || tool == "read_watch_panel" {
		var source string
		if json.Unmarshal(object["source"], &source) == nil && source == "fundamental_snapshot" {
			if projected, ok := nativeScalarRows(raw, nativeFinancialColumns); ok {
				raw = projected
			}
		}
	}
	handles, err := s.session.AcceptJSON(ctx, tool, raw)
	if err != nil || len(handles) == 0 {
		return nil, false
	}
	tables := make([]map[string]any, 0, len(handles))
	windows := studyWindows(tool, raw)
	for _, h := range handles {
		e, readErr := s.session.Read(h, 0, 1)
		if readErr != nil {
			return nil, false
		}
		entry := map[string]any{"handle": h, "source": tool, "columns": e.Columns, "rows": e.Rows, "calculation_cutoff": e.AsOf}
		if (tool == "read_market_bars" || tool == "read_sector_history") && object["requested_per_code"] != nil {
			entry["counts"], entry["through"] = object["counts"], object["through"]
			entry["coverage"] = "未复权指数日线；session_age 差一才是相邻开市日。最多预览前6行，可分页查看完整表。"
			if tool == "read_sector_history" {
				entry["coverage"] = "前复权个股日线，不含事实日。成交量单位股，缺失不可补零；按 bar_date 对齐。最多预览前6行，可分页查看完整表。"
			}
			if e.Rows > 6 {
				var preview []json.RawMessage
				if json.Unmarshal(object["rows"], &preview) == nil && len(preview) == e.Rows {
					object["rows"] = mustNativeJSON(preview[:6])
					object["preview_only"] = json.RawMessage("true")
					if tool == "read_market_bars" {
						var refs []string
						if json.Unmarshal(object["refs"], &refs) == nil && len(refs) == e.Rows {
							object["refs"] = mustNativeJSON(refs[:6])
						} else {
							delete(object, "refs")
						}
					}
				}
			}
		}
		if e.Table != nil && len(e.Table.Types) == len(e.Columns) {
			types := make([]map[string]string, len(e.Columns))
			for i, name := range e.Columns {
				types[i] = map[string]string{"name": name, "type": e.Table.Types[i]}
			}
			entry["column_types"] = types
		}
		if tool == "discover_sector_stocks" && !universe && len(handles) == 1 {
			var manifest struct {
				Total  int `json:"total"`
				Offset int `json:"offset"`
			}
			if json.Unmarshal(raw, &manifest) == nil && manifest.Offset >= 0 && manifest.Total >= 0 {
				entry["total"] = manifest.Total
				entry["offset"] = manifest.Offset
			}
		}
		if tool == "read_sector_peers" {
			for _, key := range []string{"board_code", "member_count", "covered"} {
				entry[key] = object[key]
			}
			entry["coverage"] = "仅含指定板块合格日线，covered 为可用数，member_count 为授权成员数；board_codes 仅列当前板块。"
		}
		if catalog := nativeDiscoveryCatalog(tool); catalog != nil {
			entry["universe"] = universe
			if slices.Contains(e.Columns, "high") {
				catalog["price_structure"] = "high/low 为当日高低价，prior_high 为冻结前高，resistance 仅列有依据的上方压力；缺失不可补算，不直接当作目标价。"
			}
			for key, value := range catalog {
				entry[key] = value
			}
		}
		tables = append(tables, entry)
	}
	s.mu.Lock()
	for i, h := range handles {
		if len(windows) > 0 && len(handles) == 1 {
			if s.studies == nil {
				s.studies = studySources{}
			}
			id := "sample-" + strings.TrimPrefix(h, "n_")
			s.studies[id] = windows
			tables[i]["sample_id"] = id
			tables[i]["sample_windows"] = windows
		}
		s.sources[h] = nativeSourceRef{tool: tool}
		s.tables = append(s.tables, tables[i])
	}
	s.mu.Unlock()
	if len(tables) == 0 {
		return nil, false
	}
	// Replacing only the top-level discovery field in the COPY, never retaining
	// any prior discovery field that the source might hold. Other keys remain
	// projection, preserving field values and precision from the original source.
	object["native_tables"] = json.RawMessage(mustNativeJSON(tables))
	modelOut, err := json.Marshal(object)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(modelOut), true
}

func mustNativeJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

// Add only outward-facing catalog metadata; never serialize internal sources.
func nativeDiscoveryCatalog(tool string) map[string]any {
	if tool != "discover_sector_stocks" {
		return nil
	}
	return map[string]any{
		"as_of_semantics": "as_of 是本轮计算的截止时间，不是行情时点；此表是冻结的盘后日线快照。",
		"field_semantics": map[string]string{
			"code": "A股证券代码。", "price": "冻结收盘价（元），仅含有效正价。",
			"change_pct":  "涨跌幅，单位为百分比（5 表示 5%），不是小数比例。",
			"volume":      "成交量，以同一行的 volume_unit 为准；单位不明不可跨股比较。允许缺值。",
			"volume_unit": "成交量单位（string），适用于同一行的 volume；不可把其他缺失字段补为零。",
			"turnover":    "成交额，通常为元；缺失时不可补算，零值不等于缺失。",
			"streak":      "连板数（非负整数）；0 按缺值处理，不表示无题材或未匹配到板块。",
			"board_codes": "所属已授权板块代码，以逗号分隔的 string，非数组；仅限本次授权的板块范围。",
		},
		"universe_note": "universe:true 请求载入全部授权股票供计算，并非全市场股票；仅返回有有效日线数据的记录。普通排序分页的 rows 是当前筛选结果 page_size<=30 的返回条数，total 是筛选后总记录数，offset 是该结果中的起始位置（从 0 起）。未用 universe 载入时，分页或 total 不能证明已覆盖全部授权股票，也不能据此判断全市场缺数据；输入 codes 会缩小本次筛选范围。",
	}
}
