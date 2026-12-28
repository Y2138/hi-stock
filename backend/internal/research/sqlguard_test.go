package research

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

func TestValidateSQL(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `SET enable_external_access=false; SET autoload_known_extensions=false; SET autoinstall_known_extensions=false; SET lock_configuration=true`); err != nil {
		t.Fatal(err)
	}
	handles := map[string]int{"moves": 1000, "bars": 1000, "huge": 1001}
	for _, q := range []string{"select 99 as score from bars where price>0", "select code, ? as score from bars", "select round(1.25*2,1) as score from bars", "select cast(? as double) as gain from bars"} {
		if err := validateProjection(ctx, db, q, handles, true); err == nil || !strings.HasPrefix(err.Error(), "SQL_NO_EVIDENCE") {
			t.Fatal(q, err)
		}
		if err := ValidateSQL(ctx, db, q, handles); err != nil {
			t.Fatal("legacy replay", q, err)
		}
	}
	for _, q := range []string{"select count(*) as n from bars", "select count(1) as n from bars", "select sum(case when price>0 then 1 else 0 end) as n from bars", "select code, round(price*100,2) as val from bars"} {
		if err := validateProjection(ctx, db, q, handles, true); err != nil {
			t.Fatal(q, err)
		}
	}
	for _, q := range []string{
		`SELECT code, count(*) FILTER (WHERE benchmark_ret<0) AS down_n, median(stock_ret-benchmark_ret) FILTER (WHERE benchmark_ret>0) AS up_excess FROM moves WHERE stock_ret IS NOT NULL AND benchmark_ret IS NOT NULL GROUP BY code HAVING count(*)>1 ORDER BY code DESC`,
		`select a.code, round(avg(a.x), 3) as p, max(b.z) as z from MOVES a join bars b on a.code=b.code and b.day=a.day group by a.code`,
		`select distinct code,lag(x,1,0) over(partition by code order by day) as before_x, avg(x) over(partition by code order by day rows between 4 preceding and current row) as rolling,rank() over(order by x) as r from moves`,
		`select *,cast(x as double) as val, case when x between ? and ? then null else x/nullif(y,0) end as relative from moves where code in ('a','b') and x<>0;`,
		`select quantile_cont(x,0.5) as q, count(distinct code) as n, sum(case when x>0 then 1 else 0 end) as s from moves where x>=$1 and y<=$2`,
		`select a.*, coalesce(try_cast(x as bigint),0) as val, count(*) over(partition by code) as n from moves a where not (x > 10 or y is null) order by a.code asc nulls last`,
		`select abs(-x)+1.5 as val from moves where code=';DROP TABLE moves;'`,
	} {
		if err := ValidateSQL(ctx, db, q, handles); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		``, `SELECT 1`, `select * from moves;select * from moves`, `select * from moves; delete from moves`, `update moves set x=1`, `copy moves to 'out'`, `pragma version`, `attach 'x' as y`, `load json`, `install httpfs`, `set threads=8`, `explain select * from moves`,
		`select * from secret`, `select * from main.moves`, `select * from information_schema.tables`, `select * from duckdb_tables()`, `select * from read_csv('x')`, `select * from 'x.csv'`, `select * from query('select * from moves')`, `select * from query_table('moves')`, `select * from generate_series(1,10)`, `select * from range(9999)`,
		`select (select x from secret) from moves`, `select * from (select * from moves)`, `with t as (select * from moves) select * from t`, `select * from moves union all select * from moves`, `select * replace(random() as x) from moves`, `select columns('.*') from moves`,
		`select * from moves order by x limit 2`, `select * from moves offset 1`, `select * from moves tablesample reservoir(2 rows)`, `select * from moves using sample 50%`, `select distinct on(code) * from moves`, `select count(*) from moves group by rollup(code,day)`,
		`select current_timestamp from moves`, `select CURRENT_DATE from moves`, `select localtimestamp from moves`, `select session_user from moves`, `select current_user from moves`, `select rowid from moves`, `select now() from moves`, `select random() from moves`, `select getvariable('key') from moves`, `select current_setting('home_directory') from moves`, `select getenv('HOME') from moves`, `select nextval('x') from moves`, `select version() from moves`, `select main.avg(x) from moves`, `select list(x) from moves`, `select min(x,1000) from moves`,
		`select avg(x) filter(where random()>0.1) from moves`, `select sum(x) over(order by random()) from moves`, `select lag(x) over() from moves`, `select row_number() over() from moves`, `select row_number() over(order by 1) from moves qualify row_number() over(order by 1)<3`, `select max(x) over(rows 4 preceding) from moves`, `select avg(x) over(order by day rows between random() preceding and current row) from moves`, `select x from moves order by random()`, `select x from moves where x in (select x from secret)`, `select case when x=1 then 2 else random() end from moves`, `select x from moves where x between 0 and random()`,
		`select * from moves, bars`, `select * from moves a join bars b on true`, `select * from moves a join bars b on a.x=a.x`, `select * from moves a join bars b on a.x=b.x or a.y=b.y`, `select * from moves a join bars b on a.x>b.x`, `select * from moves a join huge b on a.x=b.x`, `select * from moves a join bars b on a.x=b.x join bars c on c.x=a.x`,
		`select $2 from moves`, `select $name from moves`, "select x from moves\x00;select 2", strings.Repeat(" ", 8193),
	} {
		if err := ValidateSQL(ctx, db, q, handles); err == nil {
			t.Errorf("unexpectedly accepted %.120s", q)
		} else if strings.Contains(err.Error(), "secret") {
			t.Error("echoed private SQL")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(ValidateSQL(cancelled, db, "select * from moves", handles), context.Canceled) {
		t.Fatal("cancellation lost")
	}
}
