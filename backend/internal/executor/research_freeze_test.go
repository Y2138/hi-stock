package executor

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestResearchPart(t *testing.T) {
	s := maintenanceTestStore(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 11, 15, 0, 0, 0, marketTZ)
	c := researchContext{researchPartKey, "postclose", "2026-12-11", "2026-12-14", at, at.Add(time.Hour), at.Add(2 * time.Hour)}
	b := breadthEvidence{Samples: []breadthSample{{ID: 1, Close: 10, Previous: 9, BarTime: at, AvailableAt: at}, {ID: 2, Close: 20, Previous: 21, BarTime: at, AvailableAt: c.Cutoff}}}
	indices := []marketBar{{Code: "000300", Date: c.TradeDate, Freq: "day", At: at, Close: 4000, AvailableAt: &c.Cutoff}}
	write := func(id int64) error {
		return s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			return writeResearchPart(ctx, tx, s, id, c, b, indices)
		})
	}
	if _, _, _, err := readResearchPart(ctx, s, 1); err != sql.ErrNoRows {
		t.Fatalf("legacy snapshot: %v", err)
	}
	b.Samples[1].AvailableAt = c.Cutoff.Add(time.Nanosecond)
	if err := write(1); err == nil {
		t.Fatal("late sample accepted")
	}
	b.Samples[1].AvailableAt = c.Cutoff
	b.Samples[1].BarTime = at.AddDate(0, 0, -1)
	if err := write(1); err == nil {
		t.Fatal("prior day sample accepted")
	}
	b.Samples[1].BarTime = at
	before := at.Add(-time.Second)
	indices[0].AvailableAt = &before
	if err := write(1); err == nil {
		t.Fatal("index available before close accepted")
	}
	indices[0].AvailableAt = &c.Cutoff
	indices[0].At = at.Add(time.Nanosecond)
	if err := write(1); err == nil {
		t.Fatal("late index accepted")
	}
	indices[0].At = at
	if err := write(1); err != nil {
		t.Fatal(err)
	}
	var ref, digest string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT payload_json,payload_sha256 FROM analysis_snapshot_part WHERE snapshot_id=1 AND part_key='research.v1'`).Scan(&ref, &digest); err != nil || ref != storage.BlobPrefix+digest {
		t.Fatalf("invalid compressed reference %q: %v", ref, err)
	}
	b.Samples[0].Close, indices[0].Close = 11, 4100
	if err := write(1); err == nil {
		t.Fatal("revision replaced original evidence")
	}
	got, samples, bars, err := readResearchPart(ctx, s, 1)
	if err != nil || !got.Cutoff.Equal(c.Cutoff) || len(samples.Samples) != 2 || samples.Samples[0].Close != 10 || len(bars) != 1 || bars[0].Close != 4000 {
		t.Fatalf("replay changed: %+v %+v %+v %v", got, samples, bars, err)
	}
	checkRejected := func(id int64) {
		t.Helper()
		if _, _, _, err := readResearchPart(ctx, s, id); err == nil || errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("bad evidence read as valid or legacy: %v", err)
		}
	}
	if _, err := s.OLTP.Writer.ExecContext(ctx, `UPDATE analysis_snapshot_part SET snapshot_id=2 WHERE snapshot_id=1`); err != nil {
		t.Fatal(err)
	}
	checkRejected(2)
	if _, err := s.OLTP.Writer.ExecContext(ctx, `UPDATE analysis_snapshot_part SET snapshot_id=1 WHERE snapshot_id=2`); err != nil {
		t.Fatal(err)
	}
	// A valid Zstd stream at the wrong content address must fail both replay and deduplication.
	other, _, err := s.Blobs.Put([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	path := func(hash string) string { return filepath.Join(s.DataDir, "blobs", hash[:2], hash+".zst") }
	data, err := os.ReadFile(path(other[len(storage.BlobPrefix):]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path(digest), data, 0600); err != nil {
		t.Fatal(err)
	}
	checkRejected(1)
	b.Samples[0].Close, indices[0].Close = 10, 4000
	if _, err := s.OLTP.Writer.ExecContext(ctx, `UPDATE analysis_snapshot_part SET snapshot_id=2 WHERE snapshot_id=1`); err != nil {
		t.Fatal(err)
	}
	if err := write(1); err == nil {
		t.Fatal("bound corrupt deduplicated block")
	}
}
