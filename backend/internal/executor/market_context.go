package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type marketBoardFact struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Ref      string   `json:"ref"`
	Close    float64  `json:"close"`
	Change   float64  `json:"return_pct"`
	Turnover *float64 `json:"turnover"`
}

type marketRotation struct {
	Ref        string            `json:"ref"`
	Kind       string            `json:"kind"`
	Expected   int               `json:"expected"`
	Comparable int               `json:"comparable"`
	Rising     int               `json:"rising"`
	Leaders    []marketBoardFact `json:"leaders"`
	Laggards   []marketBoardFact `json:"laggards"`
}

type marketStructureFact struct {
	Ref       string `json:"ref"`
	Dataset   string `json:"dataset"`
	Date      string `json:"date"`
	Status    string `json:"status"`
	Count     int64  `json:"count"`
	MaxStreak *int64 `json:"max_streak,omitempty"`
}

type marketMemory struct {
	ID           int64  `json:"id"`
	Version      int64  `json:"version"`
	Title        string `json:"title"`
	SHA          string `json:"sha8"`
	Ref          string `json:"ref"`
	Review       string `json:"review_ref"`
	Content      string `json:"content"`
	Invalidation string `json:"invalidation"`
}

func readMarketContext(ctx context.Context, s *storage.Store, r marketRun, f *marketFacts) error {
	var err error
	f.Rotation, err = readMarketRotation(ctx, s, f.TradeDate, r.cutoff)
	if err != nil {
		return err
	}
	for _, group := range f.Rotation {
		if group.Comparable == 0 {
			f.Gaps = append(f.Gaps, "缺截止前可比板块日线："+group.Kind)
		}
	}
	f.Structure, err = readMarketStructure(ctx, s, f.TradeDate, r.cutoff)
	if err != nil {
		return err
	}
	for _, item := range f.Structure {
		if item.Status != "success" {
			f.Gaps = append(f.Gaps, "市场结构覆盖不足："+item.Dataset)
		}
	}
	f.Recaps, err = readMarketRecaps(ctx, s, r.date, r.cutoff)
	if err != nil {
		return err
	}
	f.Memory, err = readMarketMemory(ctx, s, r.cutoff)
	if err != nil {
		return err
	}
	f.Funds, err = llm.ReadMarketFunds(ctx, s, f.TradeDate, r.cutoff, "", "", 12)
	return err
}

func readMarketRotation(ctx context.Context, s *storage.Store, date string, cutoff time.Time) ([]marketRotation, error) {
	stamp := cutoff.Format(time.RFC3339Nano)
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT b.instrument_id,i.code,COALESCE(i.name,i.code),b.board_type FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active=1 AND b.board_type IN ('industry','concept') AND julianday(b.created_at)<=julianday(?) ORDER BY i.code`, stamp)
	if err != nil {
		return nil, err
	}
	groups := []marketRotation{{Ref: "rotation:industry:" + date, Kind: "industry"}, {Ref: "rotation:concept:" + date, Kind: "concept"}}
	boards := map[int64]marketBoardFact{}
	ids := []int64{}
	for rows.Next() {
		var id int64
		var b marketBoardFact
		if err = rows.Scan(&id, &b.Code, &b.Name, &b.Kind); err != nil {
			rows.Close()
			return nil, err
		}
		boards[id] = b
		ids = append(ids, id)
		for i := range groups {
			if groups[i].Kind == b.Kind {
				groups[i].Expected++
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return groups, err
	}
	prev, err := marketAdjacentDay(ctx, s.OLAP.DB, date, cutoff, false)
	if err != nil {
		return nil, err
	}
	rows, err = s.OLAP.DB.QueryContext(ctx, `WITH bars AS (
		SELECT instrument_id, bar_date, close, prev_close, turnover FROM market_bar
		WHERE instrument_id IN (SELECT unnest(?::BIGINT[])) AND freq='day' AND bar_date IN (?::DATE,TRY_CAST(NULLIF(?, '') AS DATE)) AND fetched_at<=? AND bar_time<=? AND close>0 AND isfinite(close) AND COALESCE(adjustment,'none') IN ('none','raw','')
		QUALIFY row_number() OVER(PARTITION BY instrument_id,bar_date ORDER BY fetched_at DESC,bar_time DESC,channel)=1)
		SELECT c.instrument_id,c.close,100*(c.close / CASE WHEN c.prev_close>0 AND isfinite(c.prev_close) THEN c.prev_close ELSE p.close END -1),CASE WHEN isfinite(c.turnover) THEN c.turnover END
		FROM bars c LEFT JOIN bars p ON p.instrument_id=c.instrument_id AND p.bar_date<c.bar_date WHERE c.bar_date=?::DATE AND ((c.prev_close>0 AND isfinite(c.prev_close)) OR p.close>0)`, ids, date, prev, cutoff, cutoff, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	quotes := map[string][]marketBoardFact{}
	for rows.Next() {
		var id int64
		var close, change float64
		var turnover *float64
		if err = rows.Scan(&id, &close, &change, &turnover); err != nil {
			return nil, err
		}
		b := boards[id]
		b.Close, b.Change, b.Turnover = close, change, turnover
		b.Ref = "board:" + b.Code + ":" + date
		quotes[b.Kind] = append(quotes[b.Kind], b)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range groups {
		g := &groups[i]
		q := quotes[g.Kind]
		g.Comparable = len(q)
		slices.SortFunc(q, func(a, b marketBoardFact) int {
			if a.Change > b.Change {
				return -1
			}
			if a.Change < b.Change {
				return 1
			}
			return strings.Compare(a.Code, b.Code)
		})
		for _, b := range q {
			if b.Change > 0 {
				g.Rising++
			}
		}
		if len(q) > 0 {
			g.Leaders = q[:min(4, len(q))]
			g.Laggards = q[max(min(4, len(q)), len(q)-4):]
		}
	}
	return groups, nil
}

func readMarketStructure(ctx context.Context, s *storage.Store, date string, cutoff time.Time) ([]marketStructureFact, error) {
	datasets := []string{"limit_up", "limit_down", "limit_break", "limit_ladder", "dragon_tiger_all"}
	out := make([]marketStructureFact, 0, len(datasets))
	for _, name := range datasets {
		item := marketStructureFact{Ref: "structure:" + name + ":" + date, Dataset: name, Date: date, Status: "missing"}
		err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT status,COALESCE(row_count,0) FROM market_special_sync_run WHERE dataset=? AND target_date=? AND status IN ('ok','success','partial') AND julianday(finished_at)<=julianday(?) ORDER BY julianday(finished_at) DESC,id DESC LIMIT 1`, name, date, cutoff.Format(time.RFC3339Nano)).Scan(&item.Status, &item.Count)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if item.Status == "ok" {
			item.Status = "success"
		}
		if err == sql.ErrNoRows {
			// Some migrated facts predate coverage records. Rows are evidence of a lower bound only.
			switch name {
			case "dragon_tiger_all":
				err = s.OLAP.DB.QueryRowContext(ctx, `SELECT count(DISTINCT instrument_id) FROM market_dragon_tiger_entry WHERE dataset_type='all' AND trade_date=?::DATE AND fetched_at<=?`, date, cutoff).Scan(&item.Count)
			case "limit_ladder":
				// A ladder snapshot without a coverage receipt cannot establish a count.
				err = nil
			default:
				err = s.OLAP.DB.QueryRowContext(ctx, `SELECT count(*),max(streak_count) FROM market_limit_event WHERE event_type=? AND trade_date=?::DATE AND fetched_at<=?`, strings.TrimPrefix(name, "limit_"), date, cutoff).Scan(&item.Count, &item.MaxStreak)
			}
			if err != nil {
				return nil, err
			}
			if item.Count > 0 {
				item.Status = "observed"
			}
		} else if name == "limit_up" {
			if err = s.OLAP.DB.QueryRowContext(ctx, `SELECT max(streak_count) FROM market_limit_event WHERE event_type='up' AND trade_date=?::DATE AND fetched_at<=?`, date, cutoff).Scan(&item.MaxStreak); err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
	return out, nil
}

type storedMarketArtifact struct {
	Schema      string                `json:"schema"`
	Kind        string                `json:"kind"`
	Formal      bool                  `json:"formal"`
	Late        bool                  `json:"late"`
	Version     string                `json:"version_id"`
	ForDate     string                `json:"for_date"`
	Created     string                `json:"created_at"`
	Indices     json.RawMessage       `json:"indices"`
	Rationale   string                `json:"rationale"`
	Deviations  []string              `json:"deviations"`
	Expectation *storedMarketArtifact `json:"expectation"`
}

func readMarketArtifact(s *storage.Store, raw, kind string, cutoff time.Time) (storedMarketArtifact, error) {
	var result storedMarketArtifact
	raw, err := s.Blobs.Resolve(raw)
	if err != nil {
		return result, err
	}
	var artifacts []storedMarketArtifact
	if json.Unmarshal([]byte(raw), &artifacts) != nil || len(artifacts) == 0 {
		return result, nil
	}
	a := artifacts[0]
	if a.Expectation != nil {
		a = *a.Expectation
	}
	at, err := time.Parse(time.RFC3339Nano, a.Created)
	if err != nil || at.After(cutoff) || a.Schema != marketExpectationSchema || a.Kind != kind || !a.Formal || a.Late || a.Version == "" {
		return result, nil
	}
	return a, nil
}

func readLegacyMarketPrior(ctx context.Context, s *storage.Store, kind, date, forDate string, cutoff time.Time) (marketPrior, error) {
	code := "market_postclose_expectation"
	if kind == "preopen" {
		code = "market_preopen_adjust"
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT r.id,COALESCE(r.artifacts,'') FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE d.code=? AND r.target_date=? AND r.status IN ('success','partial') AND COALESCE(r.evidence_replay_only,0)=0 AND julianday(r.created_at)<=julianday(?) ORDER BY r.id DESC`, code, date, cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return marketPrior{}, err
	}
	defer rows.Close()
	var out marketPrior
	var published time.Time
	for rows.Next() {
		var id int64
		var raw string
		if err = rows.Scan(&id, &raw); err != nil {
			return out, err
		}
		a, err := readMarketArtifact(s, raw, kind, cutoff)
		if err != nil {
			return out, err
		}
		if a.ForDate != forDate || len(a.Indices) < 2 || a.Indices[0] != '[' {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, a.Created)
		if at.After(published) {
			published = at
			out = marketPrior{Ref: fmt.Sprintf("%s:run:%d", kind, id), Kind: kind, Version: a.Version, Indices: a.Indices}
		}
	}
	return out, rows.Err()
}

func readMarketRecaps(ctx context.Context, s *storage.Store, date string, cutoff time.Time) ([]marketPrior, error) {
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT r.id,COALESCE(r.result_md,''),COALESCE(r.artifacts,'') FROM job_run r JOIN job_definition d ON d.id=r.job_id LEFT JOIN analysis_run_index i ON i.run_id=r.id AND i.domain='market' AND i.sub_kind='recap' WHERE d.code='market_postclose_review' AND r.target_date BETWEEN date(?,'-30 days') AND ? AND r.status IN ('success','partial') AND (i.formal=1 OR (i.run_id IS NULL AND COALESCE(r.evidence_replay_only,0)=0)) AND julianday(COALESCE(i.published_at,r.finished_at))<=julianday(?) ORDER BY r.target_date DESC,julianday(COALESCE(i.published_at,r.finished_at)) DESC,r.id DESC LIMIT 20`, date, date, cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []marketPrior
	for rows.Next() {
		var id int64
		var md, raw string
		if err = rows.Scan(&id, &md, &raw); err != nil {
			return nil, err
		}
		a, err := readMarketArtifact(s, raw, "recap", cutoff)
		if err != nil {
			return nil, err
		}
		if a.Version == "" {
			continue
		}
		text := a.Rationale
		if text == "" {
			text = strings.Join(a.Deviations, "；")
		}
		if text == "" {
			text, err = s.Blobs.Resolve(md)
			if err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		out = append(out, marketPrior{Ref: fmt.Sprintf("recap:%d:%s", id, a.Version), Kind: "recap", Version: a.Version, Summary: newsShort(text, 480)})
		if len(out) == 3 {
			break
		}
	}
	return out, rows.Err()
}

// readMarketMemory injects the active experiences that apply to the market
// domain. It deliberately drops the old review_ref LIKE 'recap:%' gate: every
// active, human-approved experience is a recall candidate regardless of which
// pipeline distilled it, and the cutoff keeps a historical replay from seeing
// experiences created after its own run.
func readMarketMemory(ctx context.Context, s *storage.Store, cutoff time.Time) ([]marketMemory, error) {
	items, err := llm.ReadActiveExperiences(ctx, s, llm.ExperienceDomainMarketSector, cutoff, llm.DefaultExperienceLimit)
	if err != nil {
		return nil, err
	}
	var out []marketMemory
	for _, item := range items {
		if strings.TrimSpace(item.Content) == "" {
			continue
		}
		content := newsShort(item.Content, 600)
		hash := sha256.Sum256([]byte(content))
		out = append(out, marketMemory{
			ID:           item.ID,
			Version:      item.Version,
			Title:        item.Title,
			SHA:          fmt.Sprintf("%x", hash[:4]),
			Ref:          fmt.Sprintf("memory:%d:v%d", item.ID, item.Version),
			Content:      content,
			Invalidation: strings.TrimSpace(item.Invalidation),
		})
	}
	return out, nil
}
