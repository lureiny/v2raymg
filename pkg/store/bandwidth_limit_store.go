package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	BandwidthScopeNode    = "node"
	BandwidthScopeInbound = "inbound"
)

// BandwidthLimitRecord holds persistent bandwidth limit settings for a node or inbound.
type BandwidthLimitRecord struct {
	Scope       string
	TargetKey   string // "" for node, "<normalized_container>:<tag>" for inbound
	UploadBps   int64
	DownloadBps int64
	UpdatedAt   int64
}

// BandwidthLimitStore abstracts persistence for node and inbound bandwidth limits.
type BandwidthLimitStore interface {
	Get(scope, targetKey string) (*BandwidthLimitRecord, error)
	List(scope string) ([]*BandwidthLimitRecord, error)
	Upsert(rec *BandwidthLimitRecord) error
	Delete(scope, targetKey string) error
}

// SQLiteBandwidthLimitStore implements BandwidthLimitStore backed by SQLite.
type SQLiteBandwidthLimitStore struct {
	db *DB
}

var _ BandwidthLimitStore = (*SQLiteBandwidthLimitStore)(nil)

// NewSQLiteBandwidthLimitStore creates a new SQLiteBandwidthLimitStore backed by db.
func NewSQLiteBandwidthLimitStore(db *DB) *SQLiteBandwidthLimitStore {
	return &SQLiteBandwidthLimitStore{db: db}
}

const selectBandwidthLimitColumns = `scope, target_key, upload_bps, download_bps, updated_at`

// Get returns the bandwidth limit record for (scope, targetKey), or (nil, nil) if not found.
func (s *SQLiteBandwidthLimitStore) Get(scope, targetKey string) (*BandwidthLimitRecord, error) {
	row := s.db.DB().QueryRow(
		`SELECT `+selectBandwidthLimitColumns+` FROM bandwidth_limits WHERE scope = ? AND target_key = ?`,
		scope, targetKey,
	)
	rec, err := scanBandwidthLimitRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("bandwidth_limit_store.Get (%q, %q): %w", scope, targetKey, err)
	}
	return rec, nil
}

// List returns bandwidth limit records ordered by (scope ASC, target_key ASC).
// An empty scope returns all records; a non-empty scope filters to that scope.
// Always returns a non-nil slice when no rows match.
func (s *SQLiteBandwidthLimitStore) List(scope string) ([]*BandwidthLimitRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if scope == "" {
		rows, err = s.db.DB().Query(
			`SELECT ` + selectBandwidthLimitColumns + ` FROM bandwidth_limits ORDER BY scope ASC, target_key ASC`,
		)
	} else {
		rows, err = s.db.DB().Query(
			`SELECT `+selectBandwidthLimitColumns+` FROM bandwidth_limits WHERE scope = ? ORDER BY scope ASC, target_key ASC`,
			scope,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("bandwidth_limit_store.List (%q): %w", scope, err)
	}
	defer rows.Close()

	records := []*BandwidthLimitRecord{}
	for rows.Next() {
		rec, err := scanBandwidthLimitRow(rows)
		if err != nil {
			return nil, fmt.Errorf("bandwidth_limit_store.List (%q) scan: %w", scope, err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bandwidth_limit_store.List (%q) rows: %w", scope, err)
	}
	return records, nil
}

// Upsert validates rec and inserts or updates the row keyed by (scope, target_key).
// When both UploadBps and DownloadBps are 0, the row is deleted automatically.
// When UpdatedAt is <= 0, it defaults to time.Now().Unix().
func (s *SQLiteBandwidthLimitStore) Upsert(rec *BandwidthLimitRecord) error {
	if rec == nil {
		return fmt.Errorf("bandwidth_limit_store.Upsert: record must not be nil")
	}
	switch rec.Scope {
	case BandwidthScopeNode:
		if rec.TargetKey != "" {
			return fmt.Errorf("bandwidth_limit_store.Upsert: target_key must be empty for scope %q", rec.Scope)
		}
	case BandwidthScopeInbound:
		if strings.TrimSpace(rec.TargetKey) == "" {
			return fmt.Errorf("bandwidth_limit_store.Upsert: target_key must not be empty for scope %q", rec.Scope)
		}
	default:
		return fmt.Errorf("bandwidth_limit_store.Upsert: invalid scope %q", rec.Scope)
	}
	if rec.UploadBps < 0 || rec.DownloadBps < 0 {
		return fmt.Errorf("bandwidth_limit_store.Upsert: upload_bps and download_bps must be >= 0")
	}
	if rec.UploadBps == 0 && rec.DownloadBps == 0 {
		return s.Delete(rec.Scope, rec.TargetKey)
	}

	updatedAt := rec.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = time.Now().Unix()
		rec.UpdatedAt = updatedAt
	}

	_, err := s.db.DB().Exec(`
		INSERT INTO bandwidth_limits (scope, target_key, upload_bps, download_bps, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(scope, target_key) DO UPDATE SET
			upload_bps = excluded.upload_bps,
			download_bps = excluded.download_bps,
			updated_at = excluded.updated_at
	`, rec.Scope, rec.TargetKey, rec.UploadBps, rec.DownloadBps, updatedAt)
	if err != nil {
		return fmt.Errorf("bandwidth_limit_store.Upsert (%q, %q): %w", rec.Scope, rec.TargetKey, err)
	}
	return nil
}

// Delete removes the bandwidth limit record for (scope, targetKey). Idempotent when absent.
func (s *SQLiteBandwidthLimitStore) Delete(scope, targetKey string) error {
	if _, err := s.db.DB().Exec(
		`DELETE FROM bandwidth_limits WHERE scope = ? AND target_key = ?`,
		scope, targetKey,
	); err != nil {
		return fmt.Errorf("bandwidth_limit_store.Delete (%q, %q): %w", scope, targetKey, err)
	}
	return nil
}

func scanBandwidthLimitRow(scanner interface{ Scan(dest ...any) error }) (*BandwidthLimitRecord, error) {
	var rec BandwidthLimitRecord
	if err := scanner.Scan(
		&rec.Scope,
		&rec.TargetKey,
		&rec.UploadBps,
		&rec.DownloadBps,
		&rec.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &rec, nil
}
