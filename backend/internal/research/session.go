package research

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// Session belongs to one serial tool loop. A handle is not an object path:
// only the private map for this attempt can resolve it to immutable content.
type Session struct {
	store          *storage.Store
	scope          Scope
	entries        map[string]Evidence
	remaining      time.Duration
	calls, scanned int
	failures       map[string]int
}

type Scope struct {
	RunID   int64     `json:"run_id"`
	Attempt int       `json:"attempt"`
	Branch  string    `json:"branch"`
	At      time.Time `json:"at"`
	Grant   string    `json:"grant"`
}

const TrendGrant = "trend.public-bars.v1"
const ChipGrant = "chip.public-bars.v1"
const RelayGrant = "relay.public-events.v1"
const MarketGrant = "market.public-index.v1"

// A per-scope brake for new analysis only. Never disables historical reads or
// replay of frozen calculations, and cannot grant active publication rights.
func ShadowModes() map[string]bool {
	enabled := runtime.GOOS == "darwin" && os.Getenv("HISTOCK_DISABLE_ISOLATED") != "1"
	modes := map[string]bool{}
	for _, grant := range []string{TrendGrant, MarketGrant, ChipGrant, RelayGrant} {
		mode := Scope{Grant: grant}.Mode()
		flag := os.Getenv("HISTOCK_DISABLE_" + strings.ToUpper(mode))
		modes[mode] = enabled && (flag == "" || flag == "0")
	}
	return modes
}

func (s Scope) Mode() string {
	switch s.Grant {
	case TrendGrant:
		return "trend_shadow"
	case ChipGrant:
		return "chip_shadow"
	case RelayGrant:
		return "relay_shadow"
	case MarketGrant:
		return "market_shadow"
	}
	return ""
}

type Analysis struct {
	Inputs  []string `json:"inputs"`
	SQL     string   `json:"sql"`
	Params  []any    `json:"params"`
	Purpose string   `json:"purpose"`
	Grain   string   `json:"grain"`
}

type Evidence struct {
	RequireData bool              `json:"require_data,omitempty"`
	Cohort      *Membership       `json:"cohort,omitempty"`
	Scope       Scope             `json:"scope"`
	Handle      string            `json:"handle"`
	Catalog     string            `json:"catalog"`
	Request     *BarRequest       `json:"request,omitempty"`
	Projection  *BarProjection    `json:"projection,omitempty"`
	Analysis    *Analysis         `json:"analysis,omitempty"`
	Sources     map[string]string `json:"sources,omitempty"`
	Engine      string            `json:"engine,omitempty"`
	Blob        string            `json:"blob"`
	Rows        int               `json:"rows"`
	ElapsedMS   int64             `json:"elapsed_ms"`
}

type Preview struct {
	Handle      string         `json:"handle"`
	EvidenceRef string         `json:"evidence_ref"`
	AsOf        time.Time      `json:"as_of"`
	Status      string         `json:"status"`
	Projection  *BarProjection `json:"projection,omitempty"`
	Table       Table          `json:"table"`
	Rows        int            `json:"rows"`
	Offset      int            `json:"offset"`
	Truncated   bool           `json:"truncated"`
	ElapsedMS   int64          `json:"elapsed_ms"`
}

func NewSession(store *storage.Store, scope Scope) (*Session, error) {
	if store == nil || scope.RunID <= 0 || scope.Attempt <= 0 || scope.Branch == "" || scope.Mode() == "" || scope.At.IsZero() || scope.At.After(time.Now()) {
		return nil, errors.New("INVALID_SCOPE")
	}
	return &Session{store: store, scope: scope, entries: map[string]Evidence{}, remaining: 45 * time.Second, failures: map[string]int{}}, nil
}
func digest(data []byte) string                  { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func (e Evidence) Ref() string                   { raw, _ := json.Marshal(e); return "research:" + digest(raw) }
func (s *Session) Manifest() map[string]Evidence { return s.entries }
func (s *Session) reserve(ctx context.Context) (context.Context, func(), error) {
	if s.calls >= 12 || s.remaining <= 0 || s.scanned >= 300000 {
		return nil, nil, errBudget
	}
	s.calls++
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, min(s.remaining, workerLimit))
	return ctx, func() { cancel(); s.remaining -= time.Since(start) }, nil
}
func (s *Session) save(ctx context.Context, e Evidence, t Table, start time.Time) (Preview, error) {
	if ctx.Err() != nil {
		return Preview{}, ctx.Err()
	}
	data, err := json.Marshal(t)
	if err != nil {
		return Preview{}, err
	}
	ref, _, err := s.store.Blobs.Put(data)
	if err != nil {
		return Preview{}, errors.New("EVIDENCE_WRITE_FAILED")
	}
	e.Catalog = CatalogVersion
	e.Scope = s.scope
	e.Handle = "r_" + strings.ToLower(rand.Text()[:12])
	e.Blob = ref
	e.Rows = len(t.Rows)
	e.ElapsedMS = time.Since(start).Milliseconds()
	s.entries[e.Handle] = e
	return preview(e, t, 0, 5)
}
func (s *Session) Query(ctx context.Context, req BarRequest) (Preview, error) {
	if s.scope.Grant == MarketGrant && (req.Kind != "index" || req.Adjustment != "none") {
		return Preview{}, errors.New("INVALID_SCOPE: 大盘影子仅允许不复权指数")
	}
	start := time.Now()
	ctx, done, err := s.reserve(ctx)
	if err != nil {
		return Preview{}, err
	}
	defer done()
	if err := req.validate(); err != nil {
		return Preview{}, err
	}
	p, err := ProjectBars(ctx, s.store.OLAP.DB, s.scope.At, req)
	if err != nil {
		if strings.HasPrefix(err.Error(), "BUDGET_EXCEEDED") {
			return Preview{}, errBudget
		}
		return Preview{}, errors.New("PROJECTION_FAILED")
	}
	t := p.Table
	p.Table = Table{}
	s.scanned += len(t.Rows)
	if s.scanned > 300000 {
		return Preview{}, errBudget
	}
	return s.save(ctx, Evidence{Request: &req, Projection: &p}, t, start)
}
func (s *Session) Analyze(ctx context.Context, a Analysis) (Preview, error) {
	start := time.Now()
	ctx, done, err := s.reserve(ctx)
	if err != nil {
		return Preview{}, err
	}
	defer done()
	if len(a.Inputs) < 1 || len(a.Inputs) > 4 || len(a.SQL) > 8192 || strings.TrimSpace(a.Purpose) == "" || strings.TrimSpace(a.Grain) == "" {
		return Preview{}, errors.New("INVALID_ANALYSIS")
	}
	e := Evidence{Analysis: &a, Sources: map[string]string{}, RequireData: true}
	for _, h := range a.Inputs {
		source, ok := s.entries[h]
		if !ok || e.Sources[h] != "" {
			return Preview{}, errors.New("UNKNOWN_HANDLE")
		}
		s.scanned += source.Rows
		e.Sources[h] = source.Ref()
	}
	if s.scanned > 300000 {
		return Preview{}, errBudget
	}
	out, err := recompute(ctx, s.store, s.scope, s.entries, e)
	if err != nil {
		key, _, _ := strings.Cut(err.Error(), ":")
		s.failures[key]++
		if s.failures[key] >= 3 {
			s.remaining = 0
		}
		return Preview{}, err
	}
	e.Engine = out.Engine
	return s.save(ctx, e, out.Table, start)
}
func load(store *storage.Store, e Evidence) (Table, error) {
	raw, err := store.Blobs.Get(e.Blob)
	var t Table
	if err == nil && storage.BlobPrefix+digest(raw) == e.Blob {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&t) == nil && len(t.Rows) == e.Rows {
			return t, nil
		}
	}
	return Table{}, errors.New("EVIDENCE_UNAVAILABLE")
}
func recompute(ctx context.Context, store *storage.Store, scope Scope, entries map[string]Evidence, e Evidence) (Result, error) {
	in := Calculation{SQL: e.Analysis.SQL, Params: e.Analysis.Params, Inputs: map[string]Table{}, RequireData: e.RequireData}
	for _, h := range e.Analysis.Inputs {
		src, ok := entries[h]
		if !ok || src.Scope != scope || src.Ref() != e.Sources[h] || src.Handle != h {
			return Result{}, errors.New("EVIDENCE_MISMATCH")
		}
		t, err := load(store, src)
		if err != nil {
			return Result{}, err
		}
		in.Inputs[h] = t
	}
	return Calculate(ctx, in)
}

// Replay accepts only a stored manifest from the host, never a model-supplied
// blob reference. Compare even row order: a changed preview is not a match.
func Replay(ctx context.Context, store *storage.Store, scope Scope, entries map[string]Evidence, h string) error {
	e, ok := entries[h]
	if !ok || e.Handle != h || scope != e.Scope || scope.Mode() == "" || e.Analysis == nil || e.Catalog != CatalogVersion {
		return errors.New("EVIDENCE_MISMATCH")
	}
	if _, err := load(store, e); err != nil {
		return err
	}
	out, err := recompute(ctx, store, scope, entries, e)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(out.Table)
	if err != nil || e.Engine != out.Engine || storage.BlobPrefix+digest(raw) != e.Blob {
		return errors.New("REPLAY_MISMATCH")
	}
	return nil
}
func (s *Session) Read(h string, offset, limit int) (Preview, error) {
	e, ok := s.entries[h]
	if !ok {
		return Preview{}, errors.New("UNKNOWN_HANDLE")
	}
	t, err := load(s.store, e)
	if err != nil {
		return Preview{}, err
	}
	return preview(e, t, offset, limit)
}
func preview(e Evidence, t Table, offset, limit int) (Preview, error) {
	if offset < 0 || offset > len(t.Rows) || limit < 1 || limit > 30 {
		return Preview{}, errors.New("INVALID_PAGE")
	}
	p := Preview{Handle: e.Handle, EvidenceRef: e.Ref(), AsOf: e.Scope.At, Status: "ok", Projection: e.Projection, Rows: len(t.Rows), Offset: offset, ElapsedMS: e.ElapsedMS, Table: Table{Columns: t.Columns, Types: t.Types, Rows: [][]any{}}}
	if e.Projection != nil {
		v := *e.Projection
		v.Coverage.MissingCodes = slices.Clone(v.Coverage.MissingCodes[:min(30, len(v.Coverage.MissingCodes))])
		p.Projection = &v
		p.Status = v.Status
	}
	for _, row := range t.Rows[offset:min(offset+limit, len(t.Rows))] {
		p.Table.Rows = append(p.Table.Rows, row)
		data, _ := json.Marshal(p)
		if len(data) > 32700 {
			p.Table.Rows = p.Table.Rows[:len(p.Table.Rows)-1]
			break
		}
	}
	if len(p.Table.Rows) == 0 && offset < len(t.Rows) {
		return Preview{}, errBudget
	}
	p.Truncated = offset+len(p.Table.Rows) < len(t.Rows)
	return p, nil
}
