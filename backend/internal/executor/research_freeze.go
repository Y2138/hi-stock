package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

const researchPartKey = "research.v1"

type researchPart struct {
	SnapshotID int64           `json:"snapshot_id"`
	Context    researchContext `json:"context"`
	Breadth    breadthEvidence `json:"breadth"`
	Indices    []marketBar     `json:"indices"`
}

func (p researchPart) validate() error {
	c := p.Context
	if err := c.validate(); err != nil {
		return err
	}
	if c.Phase == "intraday" {
		return errors.New("日线研究分片不支持盘中行情")
	}
	validDaily := func(at, available time.Time) bool {
		return at.In(marketTZ).Format(time.DateOnly) == c.TradeDate && !at.After(c.AsOf) &&
			!available.Before(c.AsOf) && !available.After(c.Cutoff)
	}
	for _, sample := range p.Breadth.Samples {
		if !validDaily(sample.BarTime, sample.AvailableAt) {
			return fmt.Errorf("广度样本 %d 行情或可用时间无效", sample.ID)
		}
	}
	for _, bar := range p.Indices {
		if bar.Date != c.TradeDate || bar.Freq != "day" || bar.AvailableAt == nil || !validDaily(bar.At, *bar.AvailableAt) {
			return fmt.Errorf("指数 %s 不属于研究行情时段", bar.Code)
		}
	}
	return nil
}

// The caller owns the run claim and binds all snapshot parts in the same transaction.
func writeResearchPart(ctx context.Context, tx *sql.Tx, store *storage.Store, snapshotID int64, c researchContext, b breadthEvidence, indices []marketBar) error {
	p := researchPart{snapshotID, c, b, indices}
	if err := p.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ref, _, err := store.Blobs.Put(raw)
	if err != nil {
		return err
	}
	// Put deduplicates by filename, so a pre-existing corrupt block must be checked too.
	stored, err := store.Blobs.Get(ref)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, stored) {
		return errors.New("研究证据块回读不一致")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO analysis_snapshot_part
		(snapshot_id,part_key,data_source,as_of,row_count,payload_json,payload_sha256,algo_version,fetched_at)
		VALUES (?,?,'duckdb',?,?,?,?,?,?)`, snapshotID, researchPartKey, c.AsOf.UTC().Format(time.RFC3339Nano),
		len(b.Samples)+len(indices), ref, fmt.Sprintf("%x", sha256.Sum256(raw)), c.Version, c.FrozenAt.UTC().Format(time.RFC3339Nano))
	return err
}

func readResearchPart(ctx context.Context, store *storage.Store, snapshotID int64) (researchContext, breadthEvidence, []marketBar, error) {
	var p researchPart
	var ref, digest, version, asOf, frozenAt string
	var count int
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT payload_json,payload_sha256,algo_version,as_of,fetched_at,row_count
		FROM analysis_snapshot_part WHERE snapshot_id=? AND part_key=?`, snapshotID, researchPartKey).
		Scan(&ref, &digest, &version, &asOf, &frozenAt, &count)
	if err != nil {
		return researchContext{}, breadthEvidence{}, nil, err
	}
	raw, err := store.Blobs.Get(ref)
	if err != nil {
		return researchContext{}, breadthEvidence{}, nil, err
	}
	if ref != storage.BlobPrefix+digest || fmt.Sprintf("%x", sha256.Sum256(raw)) != digest {
		return researchContext{}, breadthEvidence{}, nil, errors.New("研究证据摘要不一致")
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return researchContext{}, breadthEvidence{}, nil, err
	}
	c := p.Context
	if p.SnapshotID != snapshotID || version != c.Version || count != len(p.Breadth.Samples)+len(p.Indices) ||
		asOf != c.AsOf.UTC().Format(time.RFC3339Nano) || frozenAt != c.FrozenAt.UTC().Format(time.RFC3339Nano) {
		return researchContext{}, breadthEvidence{}, nil, errors.New("研究证据与快照分片不一致")
	}
	if err := p.validate(); err != nil {
		return researchContext{}, breadthEvidence{}, nil, err
	}
	return c, p.Breadth, p.Indices, nil
}
