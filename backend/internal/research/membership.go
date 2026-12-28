package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"hi-stock/backend/internal/storage"
)

// A membership is a last-observed snapshot, not proof that the exchange
// composition remained unchanged until the next poll. Never expose a future
// removal date. Missing identities or ambiguous batches invalidate the set.
type Membership struct {
	Board     string    `json:"board_code"`
	Day       string    `json:"day"`
	Cutoff    time.Time `json:"cutoff"`
	Batch     int64     `json:"batch"`
	Revision  int       `json:"revision,omitempty"`
	Effective string    `json:"effective_date"`
	Available time.Time `json:"available_at"`
	Expected  int       `json:"expected"`
	Members   []string  `json:"members"`
	Status    string    `json:"status"`
	Version   string    `json:"version,omitempty"`
}

var ErrMembership = errors.New("板块代码或查询时点无效")

func IndustrySnapshot(ctx context.Context, s *storage.Store, board, day string, at time.Time) (Membership, error) {
	m := Membership{Board: board, Day: day, Cutoff: at.UTC(), Members: []string{}, Status: "no_batch"}
	if !barCode.MatchString(board) || marketDay(day).IsZero() || day != at.In(barZone).Format(time.DateOnly) || at.After(time.Now()) || at.IsZero() {
		return m, ErrMembership
	}
	var boardID int64
	var created, updated, source string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT b.instrument_id,coalesce(b.created_at,''),coalesce(b.updated_at,''),coalesce(b.source_updated_at,'') FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.board_type='industry' AND b.source='hithink'`, board).Scan(&boardID, &created, &updated, &source)
	if errors.Is(err, sql.ErrNoRows) || err == nil && created == "" {
		m.Status = "identity_unverified"
		return m, nil
	}
	if err != nil {
		return m, err
	}
	var boardSeen time.Time
	for _, stamp := range []string{created, updated, source} {
		if stamp == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || t.After(at) {
			m.Status = "identity_unverified"
			return m, nil
		}
		if t.After(boardSeen) {
			boardSeen = t.UTC()
		}
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT id,json_extract(scope,'$.effective_date'),rows_written,finished_at FROM market_fetch_run WHERE channel='hithink' AND CASE WHEN json_valid(scope) THEN json_extract(scope,'$.pipeline')='board_membership_sync' AND json_extract(scope,'$.board_code')=? AND json_extract(scope,'$.effective_date')<=? END AND rows_written>0 AND coalesce(gaps,'[]')='[]' ORDER BY id DESC`, board, day)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	batches := map[int64]string{}
	conflict := false
	for rows.Next() {
		var id int64
		var effective, stamp string
		var n int
		if err := rows.Scan(&id, &effective, &n, &stamp); err != nil {
			return m, err
		}
		seen, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || seen.After(at) || marketDay(effective).IsZero() || seen.In(barZone).Format(time.DateOnly) != effective {
			continue
		}
		batches[id] = effective
		if seen.Equal(m.Available) {
			conflict = true
		}
		if seen.After(m.Available) {
			m.Batch, m.Effective, m.Expected, m.Available = id, effective, n, seen.UTC()
			conflict = false
		}
	}
	if err := rows.Err(); err != nil {
		return m, err
	}
	if m.Batch == 0 {
		return m, nil
	}
	if conflict || m.Expected > 6000 {
		m.Status = "batch_conflict"
		return m, nil
	}
	data, err := s.OLAP.DB.QueryContext(ctx, `WITH visible AS (SELECT id,kind,code,greatest(created_at,updated_at,source_updated_at) known FROM market_instrument WHERE created_at<=$1 AND greatest(created_at,updated_at,source_updated_at)<=$1 QUALIFY count(*) OVER(PARTITION BY code)=1)
 SELECT i.code,m.effective_from::VARCHAR,m.opened_fetch_run_id,greatest(i.known,b.known,m.created_at)
 FROM market_board_membership m JOIN visible b ON b.id=m.board_instrument_id AND b.kind='board' JOIN visible i ON i.id=m.member_instrument_id AND i.kind='stock'
 WHERE b.code=$2 AND b.id=$4 AND m.created_at<=$1 AND m.effective_from<=$3::DATE AND (m.effective_to IS NULL OR m.effective_to>$3::DATE) ORDER BY i.code LIMIT 6001`, at, board, m.Effective, boardID)
	if err != nil {
		return m, err
	}
	defer data.Close()
	codes := []string{}
	for data.Next() {
		var code, from string
		var batch *int64
		var known time.Time
		if err := data.Scan(&code, &from, &batch, &known); err != nil {
			return m, err
		}
		if batch == nil || batches[*batch] != from || !disclosureStock.MatchString(code) || len(codes) > 0 && codes[len(codes)-1] == code {
			m.Status = "unverified_membership"
			return m, nil
		}
		codes = append(codes, code)
		if known.After(m.Available) {
			m.Available = known.UTC()
		}
	}
	if err := data.Err(); err != nil {
		return m, err
	}
	if len(codes) != m.Expected {
		m.Status = "incomplete_snapshot"
		return m, nil
	}
	if boardSeen.After(m.Available) {
		m.Available = boardSeen
	}
	m.Members = codes
	m.Status = "last_observed"
	raw, _ := json.Marshal([]any{"industry.snapshot.v1", board, m.Batch, m.Effective, codes})
	m.Version = digest(raw)
	return m, nil
}
