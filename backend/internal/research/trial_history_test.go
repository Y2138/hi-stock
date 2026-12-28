package research

import (
	"database/sql"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func TestTrialHistoryRejectsInvalidTransitions(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, firstState string
		rev              int
		delta            time.Duration
		valid            bool
	}{
		{"valid", "shadow", 2, time.Microsecond, true},
		{"revision gap", "shadow", 3, time.Minute, false},
		{"missing initial revision", "", 2, time.Minute, false},
		{"timestamp rolls back", "shadow", 2, -time.Minute, false},
		{"timestamp repeats", "shadow", 2, 0, false},
		{"after suspension", "suspended", 2, time.Minute, false},
		{"after withdrawal", "withdrawn", 2, time.Minute, false},
		{"after downgrade", "downgraded", 2, time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
				if tc.firstState != "" {
					if err := appendTrialEvent(ctx, tx, tc.name, 1, base, LessonValidation{State: tc.firstState, Reason: "initial"}); err != nil {
						return err
					}
				}
				if err := appendTrialEvent(ctx, tx, tc.name, tc.rev, base.Add(tc.delta), LessonValidation{State: "shadow", Reason: "incomplete_windows"}); err != nil {
					return err
				}
				_, err := trialHistory(ctx, tx, tc.name)
				if tc.valid {
					return err
				}
				if err != errTrialHistory {
					t.Errorf("wanted invalid history, got %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
