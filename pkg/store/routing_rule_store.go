package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RoutingRuleRecord holds persistent data for a server-side routing rule scoped to a container.
type RoutingRuleRecord struct {
	ContainerType string
	Tag           string
	Priority      int32
	Enabled       bool
	OutboundTag   string
	Inbounds      []string
	Domain        []string
	DomainSuffix  []string
	DomainKeyword []string
	IPCIDR        []string
	Ports         []string
	Network       string
	RemoteURL     string
	Remark        string
	CreatedAt     int64
	UpdatedAt     int64
}

// RoutingRuleStore abstracts persistence for routing rule records.
type RoutingRuleStore interface {
	Load() ([]*RoutingRuleRecord, error)
	ListByContainer(containerType string) ([]*RoutingRuleRecord, error)
	ListByOutbound(containerType, outboundTag string) ([]*RoutingRuleRecord, error)
	Get(containerType, tag string) (*RoutingRuleRecord, error)
	Save(rec *RoutingRuleRecord) error
	Delete(containerType, tag string) error
}

// SQLiteRoutingRuleStore implements RoutingRuleStore backed by SQLite.
type SQLiteRoutingRuleStore struct {
	db *DB
}

var _ RoutingRuleStore = (*SQLiteRoutingRuleStore)(nil)

// NewSQLiteRoutingRuleStore creates a new SQLiteRoutingRuleStore backed by db.
func NewSQLiteRoutingRuleStore(db *DB) *SQLiteRoutingRuleStore {
	return &SQLiteRoutingRuleStore{db: db}
}

const selectRoutingRuleColumns = `container_type, tag, priority, enabled, outbound_tag, inbounds_json, domain_json, domain_suffix_json, domain_keyword_json, ip_cidr_json, ports_json, network, remote_url, remark, created_at, updated_at`

// Load returns all routing rule records ordered by (container_type ASC, priority ASC, tag ASC).
func (s *SQLiteRoutingRuleStore) Load() ([]*RoutingRuleRecord, error) {
	return s.queryList(
		"Load",
		`SELECT `+selectRoutingRuleColumns+` FROM routing_rules ORDER BY container_type ASC, priority ASC, tag ASC`,
	)
}

// ListByContainer returns routing rule records for containerType ordered by (priority ASC, tag ASC).
func (s *SQLiteRoutingRuleStore) ListByContainer(containerType string) ([]*RoutingRuleRecord, error) {
	if containerType == "" {
		return []*RoutingRuleRecord{}, nil
	}
	return s.queryList(
		"ListByContainer",
		`SELECT `+selectRoutingRuleColumns+` FROM routing_rules WHERE container_type = ? ORDER BY priority ASC, tag ASC`,
		containerType,
	)
}

// ListByOutbound returns routing rule records referencing outboundTag in containerType ordered by tag ASC.
func (s *SQLiteRoutingRuleStore) ListByOutbound(containerType, outboundTag string) ([]*RoutingRuleRecord, error) {
	if containerType == "" || outboundTag == "" {
		return []*RoutingRuleRecord{}, nil
	}
	return s.queryList(
		"ListByOutbound",
		`SELECT `+selectRoutingRuleColumns+` FROM routing_rules WHERE container_type = ? AND outbound_tag = ? ORDER BY tag ASC`,
		containerType, outboundTag,
	)
}

// Get returns the routing rule record for (containerType, tag), or (nil, nil) if not found.
func (s *SQLiteRoutingRuleStore) Get(containerType, tag string) (*RoutingRuleRecord, error) {
	if containerType == "" || tag == "" {
		return nil, nil
	}
	row := s.db.DB().QueryRow(
		`SELECT `+selectRoutingRuleColumns+` FROM routing_rules WHERE container_type = ? AND tag = ?`,
		containerType, tag,
	)
	rec, err := scanRoutingRuleRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("routing_rule_store.Get (%q, %q): %w", containerType, tag, err)
	}
	return rec, nil
}

// Save inserts or updates a routing rule record keyed by (container_type, tag).
// When rec.UpdatedAt is 0 it defaults to the current Unix timestamp. On update,
// an existing non-zero created_at is preserved.
func (s *SQLiteRoutingRuleStore) Save(rec *RoutingRuleRecord) error {
	if rec == nil {
		return fmt.Errorf("routing_rule_store.Save: record must not be nil")
	}
	if rec.ContainerType == "" {
		return fmt.Errorf("routing_rule_store.Save: container_type must not be empty")
	}
	if rec.Tag == "" {
		return fmt.Errorf("routing_rule_store.Save: tag must not be empty")
	}
	if rec.OutboundTag == "" {
		return fmt.Errorf("routing_rule_store.Save: outbound_tag must not be empty")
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

	enabledInt := 0
	if rec.Enabled {
		enabledInt = 1
	}

	inboundsJSON, err := marshalStringSlice(rec.Inbounds)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save inbounds: %w", err)
	}
	domainJSON, err := marshalStringSlice(rec.Domain)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save domain: %w", err)
	}
	suffixJSON, err := marshalStringSlice(rec.DomainSuffix)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save domain_suffix: %w", err)
	}
	keywordJSON, err := marshalStringSlice(rec.DomainKeyword)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save domain_keyword: %w", err)
	}
	ipCIDRJSON, err := marshalStringSlice(rec.IPCIDR)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save ip_cidr: %w", err)
	}
	portsJSON, err := marshalStringSlice(rec.Ports)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save ports: %w", err)
	}

	_, err = s.db.DB().Exec(`
		INSERT INTO routing_rules (
			container_type, tag, priority, enabled, outbound_tag,
			inbounds_json, domain_json, domain_suffix_json, domain_keyword_json,
			ip_cidr_json, ports_json, network, remote_url, remark, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(container_type, tag) DO UPDATE SET
			priority = excluded.priority,
			enabled = excluded.enabled,
			outbound_tag = excluded.outbound_tag,
			inbounds_json = excluded.inbounds_json,
			domain_json = excluded.domain_json,
			domain_suffix_json = excluded.domain_suffix_json,
			domain_keyword_json = excluded.domain_keyword_json,
			ip_cidr_json = excluded.ip_cidr_json,
			ports_json = excluded.ports_json,
			network = excluded.network,
			remote_url = excluded.remote_url,
			remark = excluded.remark,
			created_at = CASE WHEN routing_rules.created_at != 0 THEN routing_rules.created_at ELSE excluded.created_at END,
			updated_at = excluded.updated_at
	`,
		rec.ContainerType, rec.Tag, rec.Priority, enabledInt, rec.OutboundTag,
		inboundsJSON, domainJSON, suffixJSON, keywordJSON,
		ipCIDRJSON, portsJSON, rec.Network, rec.RemoteURL, rec.Remark, createdAt, updatedAt,
	)
	if err != nil {
		return fmt.Errorf("routing_rule_store.Save (%q, %q): %w", rec.ContainerType, rec.Tag, err)
	}
	return nil
}

// Delete removes the routing rule record for (containerType, tag). Idempotent when absent.
func (s *SQLiteRoutingRuleStore) Delete(containerType, tag string) error {
	if containerType == "" || tag == "" {
		return nil
	}
	if _, err := s.db.DB().Exec(
		`DELETE FROM routing_rules WHERE container_type = ? AND tag = ?`,
		containerType, tag,
	); err != nil {
		return fmt.Errorf("routing_rule_store.Delete (%q, %q): %w", containerType, tag, err)
	}
	return nil
}

func (s *SQLiteRoutingRuleStore) queryList(op, query string, args ...any) ([]*RoutingRuleRecord, error) {
	rows, err := s.db.DB().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("routing_rule_store.%s: %w", op, err)
	}
	defer rows.Close()

	records := []*RoutingRuleRecord{}
	for rows.Next() {
		rec, err := scanRoutingRuleRow(rows)
		if err != nil {
			return nil, fmt.Errorf("routing_rule_store.%s scan: %w", op, err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("routing_rule_store.%s rows: %w", op, err)
	}
	return records, nil
}

func scanRoutingRuleRow(scanner interface{ Scan(dest ...any) error }) (*RoutingRuleRecord, error) {
	var rec RoutingRuleRecord
	var enabledInt int
	var inboundsJSON, domainJSON, suffixJSON, keywordJSON, ipCIDRJSON, portsJSON string
	if err := scanner.Scan(
		&rec.ContainerType,
		&rec.Tag,
		&rec.Priority,
		&enabledInt,
		&rec.OutboundTag,
		&inboundsJSON,
		&domainJSON,
		&suffixJSON,
		&keywordJSON,
		&ipCIDRJSON,
		&portsJSON,
		&rec.Network,
		&rec.RemoteURL,
		&rec.Remark,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	); err != nil {
		return nil, err
	}
	rec.Enabled = enabledInt != 0

	var err error
	if rec.Inbounds, err = unmarshalStringSlice(inboundsJSON); err != nil {
		return nil, fmt.Errorf("decode inbounds_json: %w", err)
	}
	if rec.Domain, err = unmarshalStringSlice(domainJSON); err != nil {
		return nil, fmt.Errorf("decode domain_json: %w", err)
	}
	if rec.DomainSuffix, err = unmarshalStringSlice(suffixJSON); err != nil {
		return nil, fmt.Errorf("decode domain_suffix_json: %w", err)
	}
	if rec.DomainKeyword, err = unmarshalStringSlice(keywordJSON); err != nil {
		return nil, fmt.Errorf("decode domain_keyword_json: %w", err)
	}
	if rec.IPCIDR, err = unmarshalStringSlice(ipCIDRJSON); err != nil {
		return nil, fmt.Errorf("decode ip_cidr_json: %w", err)
	}
	if rec.Ports, err = unmarshalStringSlice(portsJSON); err != nil {
		return nil, fmt.Errorf("decode ports_json: %w", err)
	}
	return &rec, nil
}

func marshalStringSlice(in []string) (string, error) {
	if len(in) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalStringSlice(raw string) ([]string, error) {
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
