package state

import (
	"context"
	"database/sql"
	"time"
)

const accountCreditsSchema = `
ALTER TABLE accounts ADD COLUMN allow_credits INTEGER NOT NULL DEFAULT 0 CHECK (allow_credits IN (0, 1));`

const resetAttemptSchema = `ALTER TABLE accounts ADD COLUMN last_reset_attempt_ns INTEGER NOT NULL DEFAULT 0;`

func (s *Store) migrateAccountCredits() error {
	return s.immediate(func(conn *sql.Conn) error {
		ctx := context.Background()
		for _, column := range []struct{ name, schema string }{
			{"allow_credits", accountCreditsSchema},
			{"last_reset_attempt_ns", resetAttemptSchema},
		} {
			var present int
			if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('accounts') WHERE name = ?", column.name).Scan(&present); err != nil {
				return err
			}
			if present == 0 {
				if _, err := conn.ExecContext(ctx, column.schema); err != nil {
					return err
				}
			}
		}
		_, err := conn.ExecContext(ctx, "PRAGMA user_version = 11")
		return err
	})
}

func (s *Store) LastResetAttempt(ctx context.Context, accountID string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT last_reset_attempt_ns FROM accounts WHERE account_id = ?`, accountID).Scan(&at)
	return decodeTime(at), err
}

func (s *Store) RecordManualReset(ctx context.Context, accountID string, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE accounts SET last_reset_attempt_ns = ? WHERE account_id = ?`, encodeTime(now), accountID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) ClaimAutomaticReset(ctx context.Context, accountID string, now time.Time, cooldown time.Duration) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE accounts SET last_reset_attempt_ns = ?
		WHERE account_id = ? AND paused = 0 AND reauth = '' AND last_reset_attempt_ns <= ?`,
		encodeTime(now), accountID, encodeTime(now.Add(-cooldown)))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}
