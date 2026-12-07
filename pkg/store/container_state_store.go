package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ContainerStateRecord holds the persisted runtime enablement and config state
// for a single container type.
type ContainerStateRecord struct {
	ContainerType string
	Enabled       bool
	ConfigJSON    string
	UpdatedAt     int64
}

// ContainerStateStore abstracts persistence for runtime container enablement state.
type ContainerStateStore interface {
	// Get returns the record for containerType, or (nil, nil) if not found.
	Get(containerType string) (*ContainerStateRecord, error)
	// List returns all persisted container state records ordered deterministically
	// by container_type.
	List() ([]*ContainerStateRecord, error)
	// Upsert inserts or updates a container state record. When rec.UpdatedAt is 0,
	// it defaults to the current Unix timestamp.
	Upsert(rec *ContainerStateRecord) error
	// Close releases any resources held by the store.
	Close() error
}

// SQLiteContainerStateStore implements ContainerStateStore backed by SQLite.
type SQLiteContainerStateStore struct {
	db *DB
}

var _ ContainerStateStore = (*SQLiteContainerStateStore)(nil)

// NewSQLiteContainerStateStore creates a new SQLiteContainerStateStore backed by db.
func NewSQLiteContainerStateStore(db *DB) *SQLiteContainerStateStore {
	return &SQLiteContainerStateStore{db: db}
}

// Get returns the record for containerType, or (nil, nil) when not found.
func (s *SQLiteContainerStateStore) Get(containerType string) (*ContainerStateRecord, error) {
	if containerType == "" {
		return nil, nil
	}
	var rec ContainerStateRecord
	var enabledInt int
	err := s.db.DB().QueryRow(
		`SELECT container_type, enabled, config_json, updated_at FROM container_states WHERE container_type = ?`,
		containerType,
	).Scan(&rec.ContainerType, &enabledInt, &rec.ConfigJSON, &rec.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("container_state_store.Get %q: %w", containerType, err)
	}
	rec.Enabled = enabledInt != 0
	return &rec, nil
}

// List returns all records ordered by container_type ascending.
func (s *SQLiteContainerStateStore) List() ([]*ContainerStateRecord, error) {
	rows, err := s.db.DB().Query(
		`SELECT container_type, enabled, config_json, updated_at FROM container_states ORDER BY container_type`,
	)
	if err != nil {
		return nil, fmt.Errorf("container_state_store.List: %w", err)
	}
	defer rows.Close()

	records := []*ContainerStateRecord{}
	for rows.Next() {
		var rec ContainerStateRecord
		var enabledInt int
		if err := rows.Scan(&rec.ContainerType, &enabledInt, &rec.ConfigJSON, &rec.UpdatedAt); err != nil {
			return nil, fmt.Errorf("container_state_store.List scan: %w", err)
		}
		rec.Enabled = enabledInt != 0
		records = append(records, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("container_state_store.List rows: %w", err)
	}
	return records, nil
}

// Upsert inserts or updates rec in container_states.
func (s *SQLiteContainerStateStore) Upsert(rec *ContainerStateRecord) error {
	if rec == nil {
		return fmt.Errorf("container_state_store.Upsert: record must not be nil")
	}
	if rec.ContainerType == "" {
		return fmt.Errorf("container_state_store.Upsert: container_type must not be empty")
	}

	updatedAt := rec.UpdatedAt
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
		rec.UpdatedAt = updatedAt
	}

	enabledInt := 0
	if rec.Enabled {
		enabledInt = 1
	}

	_, err := s.db.DB().Exec(`
		INSERT INTO container_states (container_type, enabled, config_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(container_type) DO UPDATE SET
			enabled = excluded.enabled,
			config_json = excluded.config_json,
			updated_at = excluded.updated_at
	`, rec.ContainerType, enabledInt, rec.ConfigJSON, updatedAt)
	if err != nil {
		return fmt.Errorf("container_state_store.Upsert %q: %w", rec.ContainerType, err)
	}
	return nil
}

// Close is a no-op; the underlying DB connection is owned by StoreManager.
func (s *SQLiteContainerStateStore) Close() error {
	return nil
}
