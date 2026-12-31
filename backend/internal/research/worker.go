package research

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

const WorkerArg = "-research-worker"
const maxInput = 32 << 20
const maxOutput = 8 << 20
const workerLimit = 8 * time.Second
const maxResident = 512 << 20

type Calculation struct {
	RequireData bool             `json:"require_data,omitempty"`
	Inputs      map[string]Table `json:"inputs"`
	SQL         string           `json:"sql"`
	Params      []any            `json:"params"`
}
type Result struct {
	Table  Table  `json:"table"`
	Engine string `json:"engine"`
	Error  string `json:"error,omitempty"`
}

var workerSlots = make(chan struct{}, 2)
var errBudget = errors.New("BUDGET_EXCEEDED")
var ErrBudget = errBudget
var errUnavailable = errors.New("ISOLATION_UNAVAILABLE")

var (
	isolatedProbeOnce sync.Once
	isolatedProbeErr  error
)

// IsolatedComputeAvailable reports whether the OS sandbox worker is enabled and
// verified usable in this process. Environment/platform disables are checked
// dynamically before running the once-per-process synthetic probe.
func IsolatedComputeAvailable() bool {
	if runtime.GOOS != "darwin" || os.Getenv("HISTOCK_DISABLE_ISOLATED") == "1" || workerRSS(os.Getpid()) == 0 {
		return false
	}
	isolatedProbeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		isolatedProbeErr = ProbeWorker(ctx)
	})
	return isolatedProbeErr == nil
}

// Default-deny seatbelt profile. No application data, writable files, child
// binaries, credentials, inherited environment or network. Other platforms
// stay on curated tools until a process sandbox is available there.
const workerProfile = `(version 1)
(deny default)
(import "dyld-support.sb")
(allow process-exec (literal (param "WORKER")))
(allow file-read* (literal (param "WORKER")) (subpath "/System/Library") (subpath "/usr/lib") (literal "/dev/null"))
(allow sysctl-read)`

func Calculate(parent context.Context, in Calculation) (Result, error) {
	return calculateBounded(parent, in, workerLimit, maxResident)
}

// Sample the whole child, including native allocations outside DuckDB's
// buffer manager. This is an RSS watchdog, not a kernel allocation limit.
func calculateBounded(parent context.Context, in Calculation, timeout time.Duration, rssLimit uint64) (Result, error) {
	if err := parent.Err(); err != nil {
		return Result{}, err
	}
	if runtime.GOOS != "darwin" || os.Getenv("HISTOCK_DISABLE_ISOLATED") == "1" || workerRSS(os.Getpid()) == 0 {
		return Result{}, errUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	select {
	case workerSlots <- struct{}{}:
		defer func() { <-workerSlots }()
	case <-ctx.Done():
		if parent.Err() != nil {
			return Result{}, parent.Err()
		}
		return Result{}, errBudget
	}
	raw, err := json.Marshal(in)
	if err != nil || len(raw) > maxInput {
		return Result{}, errBudget
	}
	exe, err := os.Executable()
	if err != nil {
		return Result{}, errUnavailable
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return Result{}, errUnavailable
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-D", "WORKER="+exe, "-p", workerProfile, exe, WorkerArg)
	cmd.Dir = "/"
	cmd.Env = []string{"GOMAXPROCS=2", "GOMEMLIMIT=160MiB", "HOME=/nonexistent"}
	cmd.Stdin = bytes.NewReader(raw)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, errUnavailable
	}
	if err = cmd.Start(); err != nil {
		if parent.Err() != nil {
			return Result{}, parent.Err()
		}
		if ctx.Err() != nil {
			return Result{}, errBudget
		}
		return Result{}, errUnavailable
	}
	stop := make(chan struct{})
	watch := make(chan error, 1)
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		unknown := 0
		for {
			rss := workerRSS(cmd.Process.Pid)
			if rss > rssLimit {
				_ = cmd.Process.Kill()
				watch <- errBudget
				return
			}
			if rss == 0 {
				unknown++
			} else {
				unknown = 0
			}
			if unknown >= 3 {
				_ = cmd.Process.Kill()
				watch <- errUnavailable
				return
			}
			select {
			case <-stop:
				watch <- nil
				return
			case <-tick.C:
			}
		}
	}()
	data, readErr := io.ReadAll(io.LimitReader(pipe, maxOutput+1))
	close(stop)
	watchErr := <-watch
	if len(data) > maxOutput {
		_ = cmd.Process.Kill()
	}
	err = cmd.Wait()
	if parent.Err() != nil {
		return Result{}, parent.Err()
	}
	if ctx.Err() != nil || len(data) > maxOutput {
		return Result{}, errBudget
	}
	if watchErr != nil {
		return Result{}, watchErr
	}
	var out Result
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err != nil || readErr != nil || d.Decode(&out) != nil {
		return Result{}, errUnavailable
	}
	if out.Error != "" {
		return Result{}, errors.New(out.Error)
	}
	if out.Engine == "" || len(out.Table.Columns) == 0 {
		return Result{}, errUnavailable
	}
	return out, nil
}

// A synthetic round trip exercises the installed sandbox, SQL parser,
// memory monitor and worker binary before a paid model request is attempted.
func ProbeWorker(ctx context.Context) error {
	in := Calculation{Inputs: map[string]Table{"probe": {Columns: []string{"n"}, Types: []string{"BIGINT"}, Rows: [][]any{{1}, {2}}}}, SQL: "SELECT sum(n) AS total FROM probe"}
	out, err := Calculate(ctx, in)
	if err != nil {
		return err
	}
	if len(out.Table.Rows) != 1 || len(out.Table.Rows[0]) != 1 || out.Table.Rows[0][0] != json.Number("3") {
		return errUnavailable
	}
	return nil
}

func Worker(r io.Reader, w io.Writer) {
	var in Calculation
	d := json.NewDecoder(io.LimitReader(r, maxInput+1))
	d.UseNumber()
	if d.Decode(&in) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), workerLimit)
	defer cancel()
	out := compute(ctx, in)
	data, err := json.Marshal(out)
	if err != nil || len(data) > maxOutput {
		data = []byte(`{"error":"BUDGET_EXCEEDED"}`)
	}
	_, _ = w.Write(data)
}

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func compute(ctx context.Context, in Calculation) Result {
	if len(in.SQL) > 8192 || len(in.Inputs) < 1 || len(in.Inputs) > 4 || len(in.Params) > 32 {
		return Result{Error: errBudget.Error()}
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return Result{Error: errUnavailable.Error()}
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `SET threads=2; SET memory_limit='256MiB'; SET temp_directory=''; SET enable_external_access=false; SET autoinstall_known_extensions=false; SET autoload_known_extensions=false; SET lock_configuration=true`)
	if err != nil {
		return Result{Error: errUnavailable.Error()}
	}
	var out Result
	if db.QueryRowContext(ctx, `SELECT version()`).Scan(&out.Engine) != nil {
		return Result{Error: errUnavailable.Error()}
	}
	handles := map[string]int{}
	total := 0
	for name, t := range in.Inputs {
		total += len(t.Rows)
		if total > 120000 {
			return Result{Error: errBudget.Error()}
		}
		if !identifier.MatchString(name) || len(t.Columns) == 0 || len(t.Columns) > 48 || len(t.Columns) != len(t.Types) {
			return Result{Error: "INVALID_TABLE"}
		}
		handles[name] = len(t.Rows)
	}
	if err := validateProjection(ctx, db, in.SQL, handles, in.RequireData); err != nil {
		return Result{Error: err.Error()}
	}
	for name, t := range in.Inputs {
		if err := loadTable(ctx, db, name, t); err != nil {
			return Result{Error: "INVALID_TABLE"}
		}
	}
	for i, v := range in.Params {
		switch n := v.(type) {
		case nil, bool, string:
		case json.Number:
			if k, e := n.Int64(); e == nil {
				in.Params[i] = k
			} else if f, e := n.Float64(); e == nil {
				in.Params[i] = f
			} else {
				return Result{Error: "INVALID_PARAMETER"}
			}
		default:
			return Result{Error: "INVALID_PARAMETER"}
		}
	}
	rows, err := db.QueryContext(ctx, in.SQL, in.Params...)
	if err != nil {
		return Result{Error: "QUERY_FAILED: check column names, types, grouping and parameters"}
	}
	defer rows.Close()
	out.Table, err = readTable(rows)
	if err != nil {
		return Result{Error: err.Error()}
	}
	return out
}

func loadTable(ctx context.Context, db *sql.DB, name string, t Table) error {
	defs := []string{}
	bad := errors.New("INVALID_TABLE")
	for i, col := range t.Columns {
		if !identifier.MatchString(col) {
			return bad
		}
		switch t.Types[i] {
		case "VARCHAR", "BIGINT", "DOUBLE", "BOOLEAN":
		default:
			return bad
		}
		defs = append(defs, `"`+col+`" `+t.Types[i])
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE TABLE "`+name+`" (`+strings.Join(defs, ",")+")"); err != nil {
		return err
	}
	return conn.Raw(func(c any) (err error) {
		app, err := duckdb.NewAppenderFromConn(c.(driver.Conn), "main", name)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, app.Close()) }()
		cells := make([]driver.Value, len(t.Columns))
		for _, row := range t.Rows {
			if len(row) != len(cells) {
				return bad
			}
			for i, v := range row {
				cells[i] = v
				if n, ok := v.(json.Number); ok {
					if t.Types[i] == "BIGINT" {
						cells[i], err = n.Int64()
					} else {
						cells[i], err = n.Float64()
					}
					if err != nil {
						return bad
					}
				}
			}
			if err := app.AppendRow(cells...); err != nil {
				return err
			}
		}
		return nil
	})
}

func readTable(rows *sql.Rows) (Table, error) {
	t := Table{Rows: [][]any{}}
	cols, err := rows.ColumnTypes()
	if err != nil || len(cols) > 48 {
		return t, errBudget
	}
	seen := map[string]bool{}
	for _, col := range cols {
		name := strings.ToLower(col.Name())
		if !identifier.MatchString(name) || seen[name] {
			return t, errors.New("ALIAS_REQUIRED: use unique simple AS names for expressions")
		}
		seen[name] = true
		typ := col.DatabaseTypeName()
		switch typ {
		case "VARCHAR", "BIGINT", "BOOLEAN", "DOUBLE":
		case "INTEGER", "SMALLINT", "TINYINT", "HUGEINT":
			typ = "BIGINT"
		case "FLOAT":
			typ = "DOUBLE"
		default:
			if strings.HasPrefix(typ, "DECIMAL") {
				typ = "DOUBLE"
			} else {
				return t, errors.New("UNSUPPORTED_RESULT_TYPE")
			}
		}
		t.Columns = append(t.Columns, name)
		t.Types = append(t.Types, typ)
	}
	ptr := make([]any, len(cols))
	size := 0
	for rows.Next() {
		if len(t.Rows) >= 60000 {
			return t, errBudget
		}
		row := make([]any, len(cols))
		for i := range row {
			ptr[i] = &row[i]
		}
		if rows.Scan(ptr...) != nil {
			return t, errors.New("RESULT_READ_FAILED")
		}
		for i, v := range row {
			switch n := v.(type) {
			case *big.Int:
				if !n.IsInt64() {
					return t, errors.New("INTEGER_OVERFLOW")
				}
				row[i] = n.Int64()
			case duckdb.Decimal:
				row[i] = n.Float64()
			case float64:
				if math.IsInf(n, 0) || math.IsNaN(n) {
					return t, errors.New("NON_FINITE: use nullif for zero denominators")
				}
			}
		}
		data, err := json.Marshal(row)
		size += len(data) + 1
		if err != nil || size > maxOutput {
			return t, errBudget
		}
		t.Rows = append(t.Rows, row)
	}
	if rows.Err() != nil {
		return t, errors.New("QUERY_FAILED")
	}
	return t, nil
}
