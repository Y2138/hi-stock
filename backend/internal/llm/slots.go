package llm

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"hi-stock/backend/internal/storage"
)

// ModelSlot acquires one of the shared SQLite model call slots. The lease
// survives process crashes, and the holder check prevents late releases from
// deleting a reclaimed slot.
func ModelSlot(ctx context.Context, store *storage.Store, limit int) (func(), error) {
	if limit < 1 || store == nil || store.OLTP == nil {
		return nil, errors.New("invalid model quota configuration")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	holder := hex.EncodeToString(nonce[:])
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		now := time.Now().UTC()
		expires := now.Add(5 * time.Minute)
		if deadline, ok := ctx.Deadline(); ok {
			expires = deadline.Add(15 * time.Second)
		}
		var id int64
		err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM model_call_slot WHERE julianday(expires_at) <= julianday(?) OR (holder IS NOT NULL AND julianday(expires_at) IS NULL)`, now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			var used int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM model_call_slot WHERE holder IS NOT NULL`).Scan(&used); err != nil {
				return err
			}
			if used >= limit {
				return nil
			}
			return tx.QueryRowContext(ctx, `INSERT INTO model_call_slot(holder,acquired_at,expires_at) VALUES(?,?,?) RETURNING id`, holder, now.Format(time.RFC3339Nano), expires.UTC().Format(time.RFC3339Nano)).Scan(&id)
		})
		if err != nil {
			return nil, err
		}
		if id != 0 {
			return func() {
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				_, _ = store.OLTP.Exec(releaseCtx, `DELETE FROM model_call_slot WHERE id=? AND holder=?`, id, holder)
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-poll.C:
		}
	}
}
