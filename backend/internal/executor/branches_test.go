package executor

import (
	"context"
	"testing"

	"hi-stock/backend/internal/storage"
)

func TestFreezeJobBranchesKeepsOriginalVersion(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO agent (id,name,status,is_main) VALUES (9101,'Main','enabled',1)`,
		`INSERT INTO agent_version (id,agent_id,version_no,model_id,tools) VALUES (9101,9101,1,7,'["market"]')`,
		`INSERT INTO job_definition (id,code,config) VALUES (1,'market_postclose_review','{}')`,
		`INSERT INTO job_run (id,job_id,status,attempt_count,run_snapshot) VALUES (1,1,'running',1,'{}'),(2,1,'running',2,'{}')`,
	} {
		if _, err := store.OLTP.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	first, err := FreezeJobBranches(ctx, store, 1, "market_postclose_review")
	if err != nil || len(first) != 1 || first[0].ModelID != 7 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO agent_version (id,agent_id,version_no,model_id,tools) VALUES (9102,9101,2,8,'[]')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_run SET attempt_count=2 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	retry, err := FreezeJobBranches(ctx, store, 1, "market_postclose_review")
	if err != nil || len(retry) != 1 || retry[0].ModelID != 7 {
		t.Fatalf("retry=%+v err=%v", retry, err)
	}
	if _, err := FreezeJobBranches(ctx, store, 2, "market_postclose_review"); err == nil {
		t.Fatal("retry refroze missing snapshot")
	}
}
