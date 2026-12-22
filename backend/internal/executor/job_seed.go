package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hi-stock/backend/internal/storage"
)

// JobSeed is a job_definition row that must exist on every boot: its task is
// triggered by a user action and cannot rely on the manual "register tasks"
// endpoint having been clicked.
type JobSeed struct {
	Code, Name, JobType, Category, TriggerMode string
	Enabled                                    bool
	Config                                     map[string]any
}

// ExperienceDistillSeed returns the 经验提炼 task definition seed.
func ExperienceDistillSeed() JobSeed {
	return JobSeed{
		Code: "workbench_experience_distill", Name: "经验提炼", JobType: "analysis",
		Category: "analysis", TriggerMode: "realtime", Enabled: true,
		Config: map[string]any{"trigger_mode": "realtime", "category": "analysis"},
	}
}

// EnsureJobDefinitions inserts missing definitions and repairs the trigger
// marker on existing ones. It never rewrites a user-edited row: name, cron and
// enabled stay exactly as the operator left them.
func EnsureJobDefinitions(ctx context.Context, store *storage.Store, seeds ...JobSeed) error {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return errors.New("job definition seed requires sqlite")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		for _, seed := range seeds {
			if seed.Code == "" {
				return errors.New("job seed code is empty")
			}
			config := `{}`
			if len(seed.Config) > 0 {
				encoded, err := jsonMarshalSeed(seed.Config)
				if err != nil {
					return err
				}
				config = encoded
			}
			enabled := 0
			if seed.Enabled {
				enabled = 1
			}
			// A realtime task must never own a cron: the scheduler would start
			// firing it unattended.
			if _, err := tx.ExecContext(ctx, `INSERT INTO job_definition
				   (code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
				 VALUES (?, ?, '', ?, ?, ?, ?, ?, 0, 'global')
				 ON CONFLICT(code) DO NOTHING`,
				seed.Code, seed.Name, seed.JobType, config, enabled, now, now,
			); err != nil {
				return fmt.Errorf("seed job definition %s: %w", seed.Code, err)
			}
			if seed.TriggerMode != "realtime" && seed.TriggerMode != "" {
				continue // Scheduled definitions keep their operator-controlled schedule.
			}
			if _, err := tx.ExecContext(ctx, `UPDATE job_definition
				   SET updated_at = ?, cron = ''
				 WHERE code = ? AND COALESCE(cron,'') <> ''`,
				now, seed.Code,
			); err != nil {
				return fmt.Errorf("normalize job definition %s: %w", seed.Code, err)
			}
		}
		return nil
	})
}

func jsonMarshalSeed(value map[string]any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
