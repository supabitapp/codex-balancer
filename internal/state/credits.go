package state

import (
	"context"
	"time"
)

const accountCreditsSchema = `
ALTER TABLE accounts ADD COLUMN allow_credits INTEGER NOT NULL DEFAULT 0 CHECK (allow_credits IN (0, 1));`

const resetAttemptSchema = `ALTER TABLE accounts ADD COLUMN last_reset_attempt_ns INTEGER NOT NULL DEFAULT 0;`

func (s *Store) migrateAccountCredits() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, column := range []struct{ name, schema string }{
		{"allow_credits", accountCreditsSchema},
		{"last_reset_attempt_ns", resetAttemptSchema},
	} {
		var present int
		if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('accounts') WHERE name = ?", column.name).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := tx.Exec(column.schema); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec("PRAGMA user_version = 11"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) LastResetAttempt(ctx context.Context, accountID string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT last_reset_attempt_ns FROM accounts WHERE account_id = ?`, accountID).Scan(&at)
	return decodeTime(at), err
}

func (s *Store) ClaimReset(ctx context.Context, accountID string, now time.Time, automaticInterval time.Duration) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE accounts SET last_reset_attempt_ns = ?
		WHERE account_id = ? AND (? OR (paused = 0 AND reauth = '' AND last_reset_attempt_ns <= ?))`,
		encodeTime(now), accountID, automaticInterval == 0, encodeTime(now.Add(-automaticInterval)))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}
