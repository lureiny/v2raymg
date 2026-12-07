package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ChainRelayRecord holds persistent metadata for a provisioned cluster-internal
// chain relay downstream.
type ChainRelayRecord struct {
	RelayID          string
	ContainerType    string
	InboundTag       string
	BindPort         uint32
	Network          string
	AuthToken        string
	SourceNodeID     string
	SourceNodeName   string
	SourceInboundTag string
	CreatedAt        int64
}

// ChainRelayStore abstracts persistence for cluster-internal chain relay records.
type ChainRelayStore interface {
	Create(rec *ChainRelayRecord) error
	Get(relayID string) (*ChainRelayRecord, error)
	Delete(relayID string) error
	List() ([]*ChainRelayRecord, error)
	ListByContainer(containerType string) ([]*ChainRelayRecord, error)
	ListByInbound(containerType, inboundTag string) ([]*ChainRelayRecord, error)
}

// SQLiteChainRelayStore implements ChainRelayStore backed by SQLite.
type SQLiteChainRelayStore struct {
	db *DB
}

var _ ChainRelayStore = (*SQLiteChainRelayStore)(nil)

// NewSQLiteChainRelayStore creates a new SQLiteChainRelayStore backed by db.
func NewSQLiteChainRelayStore(db *DB) *SQLiteChainRelayStore {
	return &SQLiteChainRelayStore{db: db}
}

const selectChainRelayColumns = `relay_id, container_type, inbound_tag, bind_port, network, auth_token, source_node_id, source_node_name, source_inbound_tag, created_at`

// Create inserts a new chain relay record into chain_relays.
// When rec.Network is empty it defaults to "tcp"; when rec.CreatedAt is 0 it
// defaults to the current Unix timestamp.
func (s *SQLiteChainRelayStore) Create(rec *ChainRelayRecord) error {
	if rec == nil {
		return fmt.Errorf("chain_relay_store.Create: record must not be nil")
	}
	if rec.RelayID == "" {
		return fmt.Errorf("chain_relay_store.Create: relay_id must not be empty")
	}
	if rec.ContainerType == "" {
		return fmt.Errorf("chain_relay_store.Create: container_type must not be empty")
	}
	if rec.InboundTag == "" {
		return fmt.Errorf("chain_relay_store.Create: inbound_tag must not be empty")
	}

	network := rec.Network
	if network == "" {
		network = "tcp"
	}
	createdAt := rec.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().Unix()
		rec.CreatedAt = createdAt
	}

	_, err := s.db.DB().Exec(`
		INSERT INTO chain_relays (
			relay_id, container_type, inbound_tag, bind_port, network,
			auth_token, source_node_id, source_node_name, source_inbound_tag, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rec.RelayID, rec.ContainerType, rec.InboundTag, rec.BindPort, network,
		rec.AuthToken, rec.SourceNodeID, rec.SourceNodeName, rec.SourceInboundTag, createdAt)
	if err != nil {
		return fmt.Errorf("chain_relay_store.Create %q: %w", rec.RelayID, err)
	}
	return nil
}

// Get returns the chain relay record for relayID, or (nil, nil) if not found.
func (s *SQLiteChainRelayStore) Get(relayID string) (*ChainRelayRecord, error) {
	if relayID == "" {
		return nil, nil
	}
	row := s.db.DB().QueryRow(
		`SELECT `+selectChainRelayColumns+` FROM chain_relays WHERE relay_id = ?`,
		relayID,
	)
	rec, err := scanChainRelayRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("chain_relay_store.Get %q: %w", relayID, err)
	}
	return rec, nil
}

// Delete removes the chain relay record with relayID. Idempotent when absent.
func (s *SQLiteChainRelayStore) Delete(relayID string) error {
	if relayID == "" {
		return nil
	}
	if _, err := s.db.DB().Exec(`DELETE FROM chain_relays WHERE relay_id = ?`, relayID); err != nil {
		return fmt.Errorf("chain_relay_store.Delete %q: %w", relayID, err)
	}
	return nil
}

// List returns all chain relay records ordered deterministically by (created_at, relay_id).
func (s *SQLiteChainRelayStore) List() ([]*ChainRelayRecord, error) {
	return s.queryList(
		"List",
		`SELECT `+selectChainRelayColumns+` FROM chain_relays ORDER BY created_at ASC, relay_id ASC`,
	)
}

// ListByContainer returns all chain relay records for containerType ordered by (created_at, relay_id).
func (s *SQLiteChainRelayStore) ListByContainer(containerType string) ([]*ChainRelayRecord, error) {
	if containerType == "" {
		return []*ChainRelayRecord{}, nil
	}
	return s.queryList(
		"ListByContainer",
		`SELECT `+selectChainRelayColumns+` FROM chain_relays WHERE container_type = ? ORDER BY created_at ASC, relay_id ASC`,
		containerType,
	)
}

// ListByInbound returns all chain relay records matching (containerType, inboundTag) ordered by (created_at, relay_id).
func (s *SQLiteChainRelayStore) ListByInbound(containerType, inboundTag string) ([]*ChainRelayRecord, error) {
	if containerType == "" || inboundTag == "" {
		return []*ChainRelayRecord{}, nil
	}
	return s.queryList(
		"ListByInbound",
		`SELECT `+selectChainRelayColumns+` FROM chain_relays WHERE container_type = ? AND inbound_tag = ? ORDER BY created_at ASC, relay_id ASC`,
		containerType, inboundTag,
	)
}

func (s *SQLiteChainRelayStore) queryList(op, query string, args ...any) ([]*ChainRelayRecord, error) {
	rows, err := s.db.DB().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("chain_relay_store.%s: %w", op, err)
	}
	defer rows.Close()

	records := []*ChainRelayRecord{}
	for rows.Next() {
		rec, err := scanChainRelayRow(rows)
		if err != nil {
			return nil, fmt.Errorf("chain_relay_store.%s scan: %w", op, err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chain_relay_store.%s rows: %w", op, err)
	}
	return records, nil
}

func scanChainRelayRow(scanner interface{ Scan(dest ...any) error }) (*ChainRelayRecord, error) {
	var rec ChainRelayRecord
	var bindPort uint64
	if err := scanner.Scan(
		&rec.RelayID,
		&rec.ContainerType,
		&rec.InboundTag,
		&bindPort,
		&rec.Network,
		&rec.AuthToken,
		&rec.SourceNodeID,
		&rec.SourceNodeName,
		&rec.SourceInboundTag,
		&rec.CreatedAt,
	); err != nil {
		return nil, err
	}
	rec.BindPort = uint32(bindPort)
	if rec.Network == "" {
		rec.Network = "tcp"
	}
	return &rec, nil
}
