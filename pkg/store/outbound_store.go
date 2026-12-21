package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// OutboundRecord holds persistent data for a named outbound scoped to a container.
type OutboundRecord struct {
	ContainerType string
	Tag           string
	URI           string
	Remark        string
	ChainRefJSON  string
	ManagedBy     string
	CreatedAt     int64
	UpdatedAt     int64
}

// OutboundStore abstracts persistence for standalone outbound records.
type OutboundStore interface {
	Load() ([]*OutboundRecord, error)
	ListByContainer(containerType string) ([]*OutboundRecord, error)
	Get(containerType, tag string) (*OutboundRecord, error)
	Save(rec *OutboundRecord) error
	Delete(containerType, tag string) error
}

// SQLiteOutboundStore implements OutboundStore backed by SQLite.
type SQLiteOutboundStore struct {
	db *DB
}

var _ OutboundStore = (*SQLiteOutboundStore)(nil)

// NewSQLiteOutboundStore creates a new SQLiteOutboundStore backed by db.
func NewSQLiteOutboundStore(db *DB) *SQLiteOutboundStore {
	return &SQLiteOutboundStore{db: db}
}

const selectOutboundColumns = `container_type, tag, uri, remark, chain_ref_json, managed_by, created_at, updated_at`

// Load returns all outbound records ordered by (container_type ASC, tag ASC).
func (s *SQLiteOutboundStore) Load() ([]*OutboundRecord, error) {
	return s.queryList(
		"Load",
		`SELECT `+selectOutboundColumns+` FROM outbounds ORDER BY container_type ASC, tag ASC`,
	)
}

// ListByContainer returns outbound records for containerType ordered by tag ASC.
func (s *SQLiteOutboundStore) ListByContainer(containerType string) ([]*OutboundRecord, error) {
	if containerType == "" {
		return []*OutboundRecord{}, nil
	}
	return s.queryList(
		"ListByContainer",
		`SELECT `+selectOutboundColumns+` FROM outbounds WHERE container_type = ? ORDER BY tag ASC`,
		containerType,
	)
}

// Get returns the outbound record for (containerType, tag), or (nil, nil) if not found.
func (s *SQLiteOutboundStore) Get(containerType, tag string) (*OutboundRecord, error) {
	if containerType == "" || tag == "" {
		return nil, nil
	}
	row := s.db.DB().QueryRow(
		`SELECT `+selectOutboundColumns+` FROM outbounds WHERE container_type = ? AND tag = ?`,
		containerType, tag,
	)
	rec, err := scanOutboundRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("outbound_store.Get (%q, %q): %w", containerType, tag, err)
	}
	return rec, nil
}

// Save inserts or updates an outbound record keyed by (container_type, tag).
// When rec.UpdatedAt is 0 it defaults to the current Unix timestamp. On update,
// an existing non-zero created_at is preserved.
func (s *SQLiteOutboundStore) Save(rec *OutboundRecord) error {
	if rec == nil {
		return fmt.Errorf("outbound_store.Save: record must not be nil")
	}
	if rec.ContainerType == "" {
		return fmt.Errorf("outbound_store.Save: container_type must not be empty")
	}
	if rec.Tag == "" {
		return fmt.Errorf("outbound_store.Save: tag must not be empty")
	}

	updatedAt := rec.UpdatedAt
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
		rec.UpdatedAt = updatedAt
	}
	createdAt := rec.CreatedAt
	if createdAt == 0 {
		createdAt = updatedAt
	}

	_, err := s.db.DB().Exec(`
		INSERT INTO outbounds (
			container_type, tag, uri, remark, chain_ref_json, managed_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(container_type, tag) DO UPDATE SET
			uri = excluded.uri,
			remark = excluded.remark,
			chain_ref_json = excluded.chain_ref_json,
			managed_by = excluded.managed_by,
			created_at = CASE WHEN outbounds.created_at != 0 THEN outbounds.created_at ELSE excluded.created_at END,
			updated_at = excluded.updated_at
	`, rec.ContainerType, rec.Tag, rec.URI, rec.Remark, rec.ChainRefJSON, rec.ManagedBy, createdAt, updatedAt)
	if err != nil {
		return fmt.Errorf("outbound_store.Save (%q, %q): %w", rec.ContainerType, rec.Tag, err)
	}
	return nil
}

// Delete removes the outbound record for (containerType, tag). Idempotent when absent.
func (s *SQLiteOutboundStore) Delete(containerType, tag string) error {
	if containerType == "" || tag == "" {
		return nil
	}
	if _, err := s.db.DB().Exec(
		`DELETE FROM outbounds WHERE container_type = ? AND tag = ?`,
		containerType, tag,
	); err != nil {
		return fmt.Errorf("outbound_store.Delete (%q, %q): %w", containerType, tag, err)
	}
	return nil
}

func (s *SQLiteOutboundStore) queryList(op, query string, args ...any) ([]*OutboundRecord, error) {
	rows, err := s.db.DB().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("outbound_store.%s: %w", op, err)
	}
	defer rows.Close()

	records := []*OutboundRecord{}
	for rows.Next() {
		rec, err := scanOutboundRow(rows)
		if err != nil {
			return nil, fmt.Errorf("outbound_store.%s scan: %w", op, err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbound_store.%s rows: %w", op, err)
	}
	return records, nil
}

func scanOutboundRow(scanner interface{ Scan(dest ...any) error }) (*OutboundRecord, error) {
	var rec OutboundRecord
	if err := scanner.Scan(
		&rec.ContainerType,
		&rec.Tag,
		&rec.URI,
		&rec.Remark,
		&rec.ChainRefJSON,
		&rec.ManagedBy,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &rec, nil
}
