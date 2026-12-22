package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

var sectorMembershipMu sync.Mutex

type dueMembership struct {
	id, concept, snapshot int64
	code, kind, name      string
}

// Only a completed verification counts. The scheduled industry collector writes its
// fetch before DuckDB commits; require its parent success, not a naked fetch row.
func dueSectorMemberships(ctx context.Context, store *storage.Store, now time.Time) ([]dueMembership, error) {
	stamp := now.UTC().Format(time.RFC3339Nano)
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH checks AS (
 SELECT json_extract(f.scope,'$.board_code') code,
 max(CASE WHEN f.rows_written>0 AND f.gaps='[]' THEN julianday(f.finished_at) END) verified,
 max(julianday(f.finished_at)) attempted
 FROM market_fetch_run f LEFT JOIN data_job_run j ON j.id=f.job_run_id
 WHERE f.channel='hithink' AND json_valid(f.scope) AND julianday(f.finished_at)<=julianday(?) AND
 (json_extract(f.scope,'$.pipeline')='sector_membership_verified' OR
 (json_extract(f.scope,'$.pipeline')='board_membership_sync' AND j.job_code='data_board_membership' AND j.status='success'))
 GROUP BY 1)
 SELECT i.id,i.code,b.board_type,coalesce(i.name,i.code),coalesce(c.id,0),coalesce((SELECT s.id FROM market_concept_snapshot s WHERE s.concept_id=c.id ORDER BY julianday(s.available_at) DESC,s.id DESC LIMIT 1),0)
 FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id LEFT JOIN checks ON checks.code=i.code
 LEFT JOIN market_concept c ON c.instrument_id=i.id AND c.source='hithink'
 WHERE b.active=1 AND b.source='hithink' AND b.board_type IN ('industry','concept')
 AND (verified IS NULL OR verified<julianday(?)-7)
 ORDER BY attempted,i.code`, stamp, stamp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var due []dueMembership
	for rows.Next() {
		var b dueMembership
		if err := rows.Scan(&b.id, &b.code, &b.kind, &b.name, &b.concept, &b.snapshot); err != nil {
			return nil, err
		}
		due = append(due, b)
	}
	return due, rows.Err()
}

func refreshSectorMembership(ctx context.Context, store *storage.Store, day string) []string {
	if day != time.Now().In(marketTZ).Format(time.DateOnly) {
		return []string{"历史或未来成分不可用当前接口刷新"}
	}
	if !sectorMembershipMu.TryLock() {
		return []string{"另一运行正在更新成分，本次未重新核验，请注意旧成分风险"}
	}
	defer sectorMembershipMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	due, err := dueSectorMemberships(ctx, store, time.Now())
	if err != nil {
		return []string{"板块成分核验记录不可用，时效未知"}
	}
	if len(due) == 0 {
		return nil
	}
	var busy bool
	if err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM data_job_run WHERE job_code='data_board_membership' AND status='running')`).Scan(&busy); err != nil || busy {
		return []string{"成分采集状态不明或任务执行中，未重复刷新，时效未确认"}
	}
	client, err := datasource.NewHithinkClientFromStore(ctx, store)
	if err != nil {
		return []string{fmt.Sprintf("%d 个板块成分超过七天或未核验，行情客户端不可用", len(due))}
	}
	var failed, success int
	var examples []string
	for _, b := range due[:min(12, len(due))] {
		if ctx.Err() != nil {
			break
		}
		started := time.Now().UTC().Format(time.RFC3339Nano)
		members, e := client.FetchBoardConstituents(ctx, b.code)
		if e == nil {
			if b.kind == "industry" {
				_, _, e = storeBoardMembership(ctx, store, 0, b.id, b.code, day, members, time.Now())
			} else {
				e = saveSectorConcept(ctx, store, b, day, members)
			}
		}
		var gaps []catalogGap
		n := len(members)
		if e != nil {
			n = 0
			gaps = []catalogGap{{b.code, "成分刷新失败，未确认有效性"}}
		}
		_, logErr := recordCatalogFetch(ctx, store, 0, map[string]any{"pipeline": "sector_membership_verified", "board_code": b.code, "effective_date": day}, n, gaps, started)
		if e != nil || logErr != nil {
			failed++
			if len(examples) < 3 {
				examples = append(examples, b.code)
			}
		} else {
			success++
		}
	}
	if len(due) == success {
		return nil
	}
	for _, b := range due[success+failed:] {
		if len(examples) == 3 {
			break
		}
		examples = append(examples, b.code)
	}
	return []string{fmt.Sprintf("待核验成分 %d 个板块，本次成功 %d、失败 %d、未处理 %d；仍超七天或未经核验的板块如 %s，旧成分可能影响覆盖率与选股，缺成分不得推断个股归属", len(due), success, failed, len(due)-failed-success, strings.Join(examples, "、"))}
}

// Publish membership only after its complete DuckDB detail is committed. If
// SQLite fails, an unreferenced detail batch cannot be picked up by a retry.
func saveSectorConcept(ctx context.Context, store *storage.Store, b dueMembership, day string, members []datasource.BoardMember) error {
	now := time.Now()
	if len(members) == 0 || now.In(marketTZ).Format(time.DateOnly) != day {
		return errors.New("概念成分为空或日期无效")
	}
	observed, err := time.Parse(time.RFC3339Nano, members[0].SourceUpdatedAt)
	if err != nil || observed.After(now.Add(5*time.Minute)) || observed.In(marketTZ).Format(time.DateOnly) > day {
		return errors.New("概念来源时间无效")
	}
	identities := map[string]datasource.TickerIdentity{}
	codes := make([]string, 0, len(members))
	for _, m := range members {
		if _, dup := identities[m.Code]; dup || len(m.Code) != 9 || m.SourceUpdatedAt != members[0].SourceUpdatedAt {
			return errors.New("概念成分身份或时点不一致")
		}
		identities[m.Code] = datasource.TickerIdentity{Code: m.Code, Ticker: m.Ticker, Name: m.Name, Kind: "stock", Exchange: m.Code[7:], AssetType: "a-share", Currency: "CNY", SourceUpdatedAt: m.SourceUpdatedAt}
		codes = append(codes, m.Code)
	}
	slices.Sort(codes)
	if b.snapshot != 0 {
		var valid bool
		err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT julianday(available_at)<=julianday(?) AND (effective_date IS NULL OR effective_date<=?) AND julianday(observed_at)<=julianday(?) FROM market_concept_snapshot WHERE id=? AND concept_id=?`, now.UTC().Format(time.RFC3339Nano), day, members[0].SourceUpdatedAt, b.snapshot, b.concept).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("拒绝覆盖较新概念成分")
		}
		var same bool
		err = store.OLAP.DB.QueryRowContext(ctx, `SELECT coalesce(list(i.code ORDER BY i.code)=?::VARCHAR[],false) FROM market_concept_snapshot_member m LEFT JOIN market_instrument i ON i.id=m.member_instrument_id WHERE m.snapshot_id=?`, codes, b.snapshot).Scan(&same)
		if err != nil || same {
			return err
		}
	}
	// Most members already have mirrored identities; only sync missing ones.
	rows, err := store.OLAP.DB.QueryContext(ctx, `SELECT code,id FROM market_instrument WHERE kind='stock' AND code IN (SELECT unnest(?::VARCHAR[]))`, codes)
	if err != nil {
		return err
	}
	ids := map[string]int64{}
	for rows.Next() {
		var code string
		var id int64
		if err := rows.Scan(&code, &id); err != nil {
			rows.Close()
			return err
		}
		ids[code] = id
		delete(identities, code)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(identities) > 0 {
		added, err := storeCatalogIdentities(ctx, store, identities, now)
		if err != nil {
			return err
		}
		for code, id := range added {
			ids[code] = id
		}
	}
	list := make([]int64, len(codes))
	for i, code := range codes {
		list[i] = ids[code]
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if b.concept == 0 {
			if err := tx.QueryRowContext(ctx, `INSERT INTO market_concept(source,source_code,instrument_id,name,status,created_at,updated_at) VALUES('hithink',?,?,?,'active',?,?) RETURNING id`, b.code, b.id, b.name, stamp, stamp).Scan(&b.concept); err != nil {
				return err
			}
		}
		var sid, detailMax int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM market_concept_snapshot`).Scan(&sid); err != nil {
			return err
		}
		if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT coalesce(max(snapshot_id),0) FROM market_concept_snapshot_member`).Scan(&detailMax); err != nil {
			return err
		}
		sid = max(sid, detailMax) + 1
		if _, err := store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_concept_snapshot_member(id,snapshot_id,member_instrument_id,created_at) SELECT base+row_number() OVER(),?,member,?::TIMESTAMPTZ FROM (SELECT coalesce(max(id),0) base FROM market_concept_snapshot_member),unnest(?::BIGINT[]) AS t(member)`, sid, stamp, list); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO market_concept_snapshot(id,concept_id,observed_at,available_at,effective_date,content_sha256,member_count,revision_no,created_at) SELECT ?,?,?,?,?,?,?,coalesce(max(revision_no),0)+1,? FROM market_concept_snapshot WHERE concept_id=?`, sid, b.concept, members[0].SourceUpdatedAt, time.Now().UTC().Format(time.RFC3339Nano), day, fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(codes, "\n")))), len(list), stamp, b.concept)
		return err
	})
}
