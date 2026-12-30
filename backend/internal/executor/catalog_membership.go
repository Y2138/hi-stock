package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

func syncBoardMemberships(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, run int64, target string, now time.Time) (string, error) {
	if !sectorMembershipMu.TryLock() {
		return "", errors.New("板块成分正在核验，请稍后重试")
	}
	defer sectorMembershipMu.Unlock()
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT i.id,i.code FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.active=1 AND b.source='hithink' AND b.board_type='industry' ORDER BY i.code`)
	if err != nil {
		return "", err
	}
	type board struct {
		id   int64
		code string
	}
	var boards []board
	for rows.Next() {
		var b board
		if err := rows.Scan(&b.id, &b.code); err != nil {
			rows.Close()
			return "", err
		}
		boards = append(boards, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()
	if len(boards) == 0 {
		return "", errors.New("没有可同步的行业板块")
	}
	completed, count, opened, closed := 0, 0, 0, 0
	var gaps []catalogGap
	var sampleErrs []string
	seenErr := map[string]bool{}
	for _, b := range boards {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		members, err := client.FetchBoardConstituents(ctx, b.code)
		var o, c int
		if err == nil {
			o, c, err = storeBoardMembership(ctx, store, run, b.id, b.code, target, members, time.Now())
		}
		if err != nil {
			msg := strings.TrimSpace(err.Error())
			gap := catalogGap{b.code, fmt.Sprintf("板块成分获取或写入失败（保留已有成分）：%s", msg)}
			gaps = append(gaps, gap)
			if len(sampleErrs) < 5 && !seenErr[msg] {
				seenErr[msg] = true
				sampleErrs = append(sampleErrs, fmt.Sprintf("%s: %s", b.code, msg))
			}
			if _, e := recordCatalogFetch(ctx, store, run, map[string]any{"pipeline": "board_membership_sync", "board_code": b.code, "effective_date": target}, 0, []catalogGap{gap}, now.UTC().Format(time.RFC3339Nano)); e != nil {
				return "", e
			}
			continue
		}
		completed++
		count += len(members)
		opened += o
		closed += c
	}
	report := fmt.Sprintf("行业成分同步：板块 %d/%d，成分 %d，新增 %d，关闭 %d，缺口 %d。", completed, len(boards), count, opened, closed, len(gaps))
	if completed == 0 {
		return report, fmt.Errorf("行业成分全部失败（%d/%d）：%s", len(gaps), len(boards), strings.Join(sampleErrs, "；"))
	}
	if len(gaps) > 0 {
		return report, scheduler.PartialResult(fmt.Sprintf("%s 失败样例：%s", report, strings.Join(sampleErrs, "；")))
	}
	// Concept coverage is supplemental. A single retired concept must not
	// block the downstream industry readiness gate for the whole week.
	concepts, err := syncConceptMemberships(ctx, store, client, run, target)
	return report + concepts, err
}

func syncConceptMemberships(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, run int64, target string) (string, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT i.id,i.code,coalesce(i.name,i.code),coalesce(c.id,0),
	 coalesce((SELECT s.id FROM market_concept_snapshot s WHERE s.concept_id=c.id ORDER BY julianday(s.available_at) DESC,s.id DESC LIMIT 1),0)
	 FROM market_board b JOIN market_instrument i ON i.id=b.instrument_id
	 LEFT JOIN market_concept c ON c.instrument_id=i.id AND c.source='hithink'
	 WHERE b.active=1 AND b.source='hithink' AND b.board_type='concept' ORDER BY 5,i.code`)
	if err != nil {
		return "", err
	}
	var boards []dueMembership
	for rows.Next() {
		var b dueMembership
		if err := rows.Scan(&b.id, &b.code, &b.name, &b.concept, &b.snapshot); err != nil {
			rows.Close()
			return "", err
		}
		boards = append(boards, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	gaps := []string{}
	ok := 0
	for _, b := range boards {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		start := time.Now().UTC().Format(time.RFC3339Nano)
		members, e := client.FetchBoardConstituents(ctx, b.code)
		if e == nil {
			e = saveSectorConcept(ctx, store, b, target, members)
		}
		var missing []catalogGap
		n := len(members)
		if e != nil {
			n = 0
			missing = []catalogGap{{b.code, e.Error()}}
			gaps = append(gaps, b.code+" "+b.name+"："+e.Error())
		} else {
			ok++
		}
		if _, err := recordCatalogFetch(ctx, store, run, map[string]any{"pipeline": "sector_membership_verified", "board_code": b.code, "effective_date": target}, n, missing, start); err != nil {
			return "", err
		}
		if dailyVendorStop(e) {
			gaps = append(gaps, fmt.Sprintf("概念成分因限流或授权异常中止，剩余 %d 个未核验", len(boards)-ok-len(gaps)))
			break
		}
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE data_job_run SET data_gaps=? WHERE id=? AND job_code='data_board_membership'`, marketJSONString(gaps), run); err != nil {
		return "", err
	}
	report := fmt.Sprintf("概念成分核验 %d/%d，失败或未核验保留原快照。", ok, len(boards))
	if ok == 0 && len(boards) > 0 {
		return report, scheduler.PartialResult(report)
	}
	return report, nil
}

func storeBoardMembership(ctx context.Context, store *storage.Store, run, boardID int64, code, target string, members []datasource.BoardMember, now time.Time) (int, int, error) {
	if len(members) == 0 {
		return 0, 0, errors.New("成分为空")
	}
	if _, err := time.Parse(time.DateOnly, target); err != nil {
		return 0, 0, err
	}
	var mirrorCode string
	if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT code FROM market_instrument WHERE id=?`, boardID).Scan(&mirrorCode); err != nil {
		return 0, 0, err
	}
	if mirrorCode != code {
		return 0, 0, errors.New("板块 ID 不一致")
	}
	identities := map[string]datasource.TickerIdentity{}
	ts := now.UTC().Format(time.RFC3339Nano)
	for _, m := range members {
		observed, err := time.Parse(time.RFC3339Nano, m.SourceUpdatedAt)
		if err != nil {
			return 0, 0, fmt.Errorf("成分来源时点无效(%q): %w", m.SourceUpdatedAt, err)
		}
		observedDate := observed.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly)
		if observedDate > target || observed.After(now.Add(5*time.Minute)) {
			return 0, 0, fmt.Errorf("成分来源时点晚于目标日(source=%s, target=%s)", observedDate, target)
		}
		parts := strings.Split(m.Code, ".")
		if len(parts) != 2 || m.Name == "" || len(parts[0]) != 6 || (parts[1] != "SH" && parts[1] != "SZ" && parts[1] != "BJ") {
			return 0, 0, errors.New("成分身份无效")
		}
		if _, ok := identities[m.Code]; ok {
			return 0, 0, errors.New("重复成分")
		}
		identities[m.Code] = datasource.TickerIdentity{Code: m.Code, Ticker: m.Ticker, Name: m.Name, Kind: "stock", Exchange: parts[1], AssetType: "a-share", Currency: "CNY", SourceUpdatedAt: m.SourceUpdatedAt}
	}
	ids, err := storeCatalogIdentities(ctx, store, identities, now)
	if err != nil {
		return 0, 0, err
	}
	tx, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var future int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM market_board_membership WHERE board_instrument_id=? AND (effective_from>CAST(? AS DATE) OR effective_to>CAST(? AS DATE))`, boardID, target, target).Scan(&future); err != nil {
		return 0, 0, err
	}
	if future > 0 {
		return 0, 0, errors.New("拒绝覆盖未来已知成分历史")
	}
	rows, err := tx.QueryContext(ctx, `SELECT member_instrument_id,CAST(effective_from AS VARCHAR) FROM market_board_membership WHERE board_instrument_id=? AND effective_to IS NULL`, boardID)
	if err != nil {
		return 0, 0, err
	}
	active := map[int64]string{}
	for rows.Next() {
		var id int64
		var from string
		if err := rows.Scan(&id, &from); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if _, ok := active[id]; ok {
			rows.Close()
			return 0, 0, errors.New("已有成分区间重叠")
		}
		active[id] = from
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, err
	}
	rows.Close()
	// A successful, validated unpaginated snapshot is authoritative. Empty or malformed responses never reach this point.
	fetchID, err := recordCatalogFetch(ctx, store, run, map[string]any{"pipeline": "board_membership_sync", "board_code": code, "effective_date": target}, len(ids), nil, ts)
	if err != nil {
		return 0, 0, err
	}
	incoming := map[int64]bool{}
	for _, id := range ids {
		incoming[id] = true
	}
	opened, closed := 0, 0
	for id, from := range active {
		if incoming[id] {
			continue
		}
		if from == target {
			_, err = tx.ExecContext(ctx, `DELETE FROM market_board_membership WHERE board_instrument_id=? AND member_instrument_id=? AND effective_from=CAST(? AS DATE)`, boardID, id, target)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE market_board_membership SET effective_to=CAST(? AS DATE),closed_fetch_run_id=? WHERE board_instrument_id=? AND member_instrument_id=? AND effective_to IS NULL`, target, fetchID, boardID, id)
		}
		if err != nil {
			return 0, 0, err
		}
		closed++
	}
	for id := range incoming {
		if _, ok := active[id]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO market_board_membership (board_instrument_id,member_instrument_id,effective_from,opened_fetch_run_id,created_at) VALUES (?,?,CAST(? AS DATE),?,CAST(? AS TIMESTAMPTZ))`, boardID, id, target, fetchID, ts); err != nil {
			return 0, 0, err
		}
		opened++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return opened, closed, nil
}
