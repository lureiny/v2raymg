package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
)

var (
	ErrOneTimeSubTokenLimitReached = errors.New("active one-time subscription token limit reached")
	ErrOneTimeSubTokenNotFound     = errors.New("one-time subscription token not found")
)

type OneTimeSubTokenRecord struct {
	ID          string
	Username    string
	TokenHash   string
	TokenPrefix string
	CreatedAt   int64
	ExpiresAt   int64 // 0 = never expires
}

type OneTimeSubTokenStore interface {
	Create(rec *OneTimeSubTokenRecord, maxActivePerUser int, now int64) error
	ListActiveByUser(username string, now int64) ([]*OneTimeSubTokenRecord, error)
	DeleteByID(id, username string) error
	Consume(tokenHash string, now int64) (username string, ok bool, err error)
}

// SQLiteOneTimeSubTokenStore implements OneTimeSubTokenStore backed by SQLite.
// mu serializes mutating and consume transactions to avoid SQLite WAL lock-upgrade
// SQLITE_BUSY errors under concurrent goroutines.
type SQLiteOneTimeSubTokenStore struct {
	db *DB
	mu sync.Mutex
}

var _ OneTimeSubTokenStore = (*SQLiteOneTimeSubTokenStore)(nil)

// NewSQLiteOneTimeSubTokenStore creates a new SQLiteOneTimeSubTokenStore backed by db.
func NewSQLiteOneTimeSubTokenStore(db *DB) *SQLiteOneTimeSubTokenStore {
	return &SQLiteOneTimeSubTokenStore{db: db}
}

// Create prunes expired tokens for rec.Username, enforces maxActivePerUser when > 0,
// and inserts rec in a single transaction.
func (s *SQLiteOneTimeSubTokenStore) Create(rec *OneTimeSubTokenRecord, maxActivePerUser int, now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec == nil {
		return fmt.Errorf("one_time_sub_token_store.Create: record must not be nil")
	}
	if rec.ID == "" {
		return fmt.Errorf("one_time_sub_token_store.Create: id must not be empty")
	}
	if rec.Username == "" {
		return fmt.Errorf("one_time_sub_token_store.Create: username must not be empty")
	}
	if rec.TokenHash == "" {
		return fmt.Errorf("one_time_sub_token_store.Create: token_hash must not be empty")
	}

	return WithTx(context.Background(), s.db.DB(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`DELETE FROM one_time_sub_tokens WHERE username = ? AND expires_at > 0 AND expires_at <= ?`,
			rec.Username, now,
		); err != nil {
			return fmt.Errorf("one_time_sub_token_store.Create prune: %w", err)
		}

		if maxActivePerUser > 0 {
			var count int
			if err := tx.QueryRow(
				`SELECT COUNT(*) FROM one_time_sub_tokens WHERE username = ?`,
				rec.Username,
			).Scan(&count); err != nil {
				return fmt.Errorf("one_time_sub_token_store.Create count: %w", err)
			}
			if count >= maxActivePerUser {
				return ErrOneTimeSubTokenLimitReached
			}
		}

		if _, err := tx.Exec(
			`INSERT INTO one_time_sub_tokens (id, username, token_hash, token_prefix, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.Username, rec.TokenHash, rec.TokenPrefix, rec.CreatedAt, rec.ExpiresAt,
		); err != nil {
			return fmt.Errorf("one_time_sub_token_store.Create insert %q: %w", rec.ID, err)
		}
		return nil
	})
}

// ListActiveByUser returns active (non-expired) token metadata for username,
// ordered by (created_at DESC, id DESC). TokenHash is intentionally omitted.
func (s *SQLiteOneTimeSubTokenStore) ListActiveByUser(username string, now int64) ([]*OneTimeSubTokenRecord, error) {
	rows, err := s.db.DB().Query(
		`SELECT id, username, token_prefix, created_at, expires_at
		 FROM one_time_sub_tokens
		 WHERE username = ? AND (expires_at = 0 OR expires_at > ?)
		 ORDER BY created_at DESC, id DESC`,
		username, now,
	)
	if err != nil {
		return nil, fmt.Errorf("one_time_sub_token_store.ListActiveByUser: %w", err)
	}
	defer rows.Close()

	records := []*OneTimeSubTokenRecord{}
	for rows.Next() {
		var rec OneTimeSubTokenRecord
		if err := rows.Scan(&rec.ID, &rec.Username, &rec.TokenPrefix, &rec.CreatedAt, &rec.ExpiresAt); err != nil {
			return nil, fmt.Errorf("one_time_sub_token_store.ListActiveByUser scan: %w", err)
		}
		records = append(records, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("one_time_sub_token_store.ListActiveByUser rows: %w", err)
	}
	return records, nil
}

// DeleteByID removes the token identified by (id, username), returning
// ErrOneTimeSubTokenNotFound when no matching row exists.
func (s *SQLiteOneTimeSubTokenStore) DeleteByID(id, username string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.DB().Exec(
		`DELETE FROM one_time_sub_tokens WHERE id = ? AND username = ?`,
		id, username,
	)
	if err != nil {
		return fmt.Errorf("one_time_sub_token_store.DeleteByID %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("one_time_sub_token_store.DeleteByID %q rows affected: %w", id, err)
	}
	if n == 0 {
		return ErrOneTimeSubTokenNotFound
	}
	return nil
}

// Consume atomically looks up and deletes the token identified by tokenHash.
// Expired tokens are deleted and reported as (username="", ok=false, err=nil).
func (s *SQLiteOneTimeSubTokenStore) Consume(tokenHash string, now int64) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var outUsername string
	var outOK bool
	err := WithTx(context.Background(), s.db.DB(), func(tx *sql.Tx) error {
		var username string
		var expiresAt int64
		err := tx.QueryRow(
			`SELECT username, expires_at FROM one_time_sub_tokens WHERE token_hash = ?`,
			tokenHash,
		).Scan(&username, &expiresAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("one_time_sub_token_store.Consume select: %w", err)
		}

		res, err := tx.Exec(
			`DELETE FROM one_time_sub_tokens WHERE token_hash = ?`,
			tokenHash,
		)
		if err != nil {
			return fmt.Errorf("one_time_sub_token_store.Consume delete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("one_time_sub_token_store.Consume rows affected: %w", err)
		}
		if expiresAt > 0 && expiresAt <= now {
			return nil
		}
		if n != 1 {
			return nil
		}

		outUsername = username
		outOK = true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return outUsername, outOK, nil
}
