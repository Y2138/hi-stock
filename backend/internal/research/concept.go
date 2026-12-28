package research

import (
	"context"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// Concept membership was sealed by the producer as sorted newline-separated
// codes. The digest proves those codes only, never historical names or weights.
func ConceptSnapshot(ctx context.Context, s *storage.Store, code string, at time.Time) (Membership, error) {
	m := Membership{Board: code, Day: at.In(barZone).Format(time.DateOnly), Cutoff: at.UTC(), Status: "no_batch", Members: []string{}}
	if !barCode.MatchString(code) || at.IsZero() || at.After(time.Now()) {
		return m, ErrMembership
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT s.id,coalesce(s.revision_no,0),coalesce(s.member_count,0),coalesce(s.effective_date,''),coalesce(s.content_sha256,''),coalesce(s.observed_at,''),coalesce(s.available_at,''),coalesce(s.created_at,''),coalesce(c.created_at,''),coalesce(c.updated_at,''),coalesce(c.source_updated_at,'') FROM market_concept c JOIN market_concept_snapshot s ON s.concept_id=c.id WHERE c.source='hithink' AND c.source_code=? ORDER BY s.revision_no DESC,s.id DESC`, code)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	var sum string
	var selected time.Time
	for rows.Next() {
		var id int64
		var rev, count int
		var day, hash string
		var times [6]string
		if err := rows.Scan(&id, &rev, &count, &day, &hash, &times[0], &times[1], &times[2], &times[3], &times[4], &times[5]); err != nil {
			return m, err
		}
		if day > m.Day {
			continue
		}
		known := time.Time{}
		var observed time.Time
		for i, v := range times {
			if i >= 4 && v == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				m.Status = "time_unverified"
				return m, nil
			}
			if i == 0 {
				observed = t
			}
			if t.After(known) {
				known = t
			}
		}
		if known.After(at) {
			continue
		}
		if m.Batch != 0 {
			if m.Revision == rev || observed.After(selected) || day > m.Effective {
				m.Status = "batch_conflict"
				return m, nil
			}
			continue
		}
		if marketDay(day).IsZero() || rev < 1 || count <= 0 || count > 6000 || len(hash) != 64 {
			m.Status = "unverified_membership"
			return m, nil
		}
		m.Batch, m.Revision, m.Expected, m.Effective, m.Available = id, rev, count, day, known.UTC()
		sum = hash
		selected = observed
	}
	if err := rows.Err(); err != nil {
		return m, err
	}
	if m.Batch == 0 {
		return m, nil
	}
	members, err := s.OLAP.DB.QueryContext(ctx, `SELECT coalesce(i.code,''),m.created_at FROM market_concept_snapshot_member m LEFT JOIN market_instrument i ON i.id=m.member_instrument_id AND i.kind='stock' WHERE m.snapshot_id=? ORDER BY i.code LIMIT 6001`, m.Batch)
	if err != nil {
		return m, err
	}
	defer members.Close()
	codes := []string{}
	for members.Next() {
		var member string
		var stamp *time.Time
		if err := members.Scan(&member, &stamp); err != nil {
			return m, err
		}
		if stamp == nil || stamp.After(at) || !disclosureStock.MatchString(member) || len(codes) > 0 && codes[len(codes)-1] == member {
			m.Status = "incomplete_snapshot"
			return m, nil
		}
		codes = append(codes, member)
		if stamp.After(m.Available) {
			m.Available = stamp.UTC()
		}
	}
	if err := members.Err(); err != nil {
		return m, err
	}
	if len(codes) != m.Expected || digest([]byte(strings.Join(codes, "\n"))) != sum {
		m.Status = "unverified_membership"
		return m, nil
	}
	m.Status = "last_observed"
	m.Members = codes
	m.Version = sum
	return m, nil
}
