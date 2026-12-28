package ops

import (
	"net/http"
	"strings"
	"testing"
)

func TestResearchBlindPanelRejectsInvalidMissingAndPrivateRuns(t *testing.T) {
	h := newTestAPI(t, Hooks{})
	execSQL(t, h.store, `INSERT INTO job_run(id,job_id,scope_key,status,formal,side_effect_policy,log,result_md,run_snapshot)
		VALUES(999,'market','market_shadow','failed',0,'none','private-log-999','private-result-999','private-snapshot-999'),
		      (1000,'market','global','success',0,'none','private-log-other','private-result-other','private-snapshot-other'),
		      (1001,'market','global','failed',1,'none','private-log-formal','private-result-formal','private-snapshot-formal')`)
	execSQL(t, h.store, `INSERT INTO job_run_output(run_id,markdown) VALUES
		(999,'private-output-999'),(1000,'private-output-other'),(1001,'private-output-formal')`)
	execSQL(t, h.store, `INSERT INTO task_submission(run_id,stage,content) VALUES
		(999,'private-stage-999','private-submission-999'),(1000,'private-stage-other','private-submission-other'),(1001,'private-stage-formal','private-submission-formal')`)

	for _, tc := range []struct {
		id, want int
		private  []string
	}{
		{id: 0, want: http.StatusBadRequest, private: []string{"private-"}},
		{id: 998, want: http.StatusNotFound, private: []string{"private-"}},
		{id: 999, want: http.StatusNotFound, private: []string{"private-", "999"}},
		{id: 1000, want: http.StatusNotFound, private: []string{"private-", "other"}},
		{id: 1001, want: http.StatusNotFound, private: []string{"private-", "formal"}},
	} {
		t.Run(idString(int64(tc.id)), func(t *testing.T) {
			status, body := requestJSON(t, h.mux, "GET", researchPath+"blind/"+idString(int64(tc.id)), nil)
			requireStatus(t, status, tc.want, body)
			if body == nil {
				t.Fatal("missing response body")
			}
			encoded := strings.ToLower(marshalJSON(body))
			for _, text := range tc.private {
				if strings.Contains(encoded, text) {
					t.Fatalf("private run text leaked for id %d: %s", tc.id, encoded)
				}
			}
		})
	}
}
