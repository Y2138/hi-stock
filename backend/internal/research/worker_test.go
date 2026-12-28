package research

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == WorkerArg {
		Worker(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func exampleCalculation() Calculation {
	return Calculation{Inputs: map[string]Table{"bars": {Columns: []string{"code", "price", "qty"}, Types: []string{"VARCHAR", "DOUBLE", "BIGINT"}, Rows: [][]any{{"A", 1.5, 4}, {"B", 3.0, 7}, {"C", nil, 9}}}}, SQL: "select code,price*qty as amount from bars where price > ? order by code", Params: []any{1}}
}
func TestWorker(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("no process sandbox")
	}
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "0")
	if err := ProbeWorker(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := calculateBounded(t.Context(), exampleCalculation(), workerLimit, 1); !errors.Is(err, errBudget) {
		t.Fatal("rss", err)
	}
	if _, err := calculateBounded(t.Context(), exampleCalculation(), time.Nanosecond, maxResident); !errors.Is(err, errBudget) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("timeout", err)
	}
	in := exampleCalculation()
	out, err := Calculate(t.Context(), in)
	if err != nil || len(out.Table.Rows) != 2 || out.Table.Rows[1][0] != "B" {
		t.Fatal(out, err)
	}
	in = Calculation{Inputs: map[string]Table{"moves": out.Table}, SQL: "select sum(amount) as total, count(*) as n from moves"}
	out, err = Calculate(t.Context(), in)
	if err != nil || len(out.Table.Rows) != 1 || out.Table.Rows[0][0].(interface{ String() string }).String() != "27" {
		t.Fatal(out, err)
	}
	for _, q := range []string{"select * from bars", "select * from information_schema.tables", "select * from moves; select 1", "select random() from moves"} {
		in.SQL = q
		if _, err := Calculate(t.Context(), in); err == nil || errors.Is(err, errUnavailable) {
			t.Fatal(q, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Calculate(ctx, in); !errors.Is(err, context.Canceled) && !errors.Is(err, errUnavailable) {
		t.Fatal(err)
	}
	t.Setenv("HISTOCK_DISABLE_ISOLATED", "1")
	if _, err := Calculate(t.Context(), in); !errors.Is(err, errUnavailable) {
		t.Fatal(err)
	}
}
