package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// MigrateLegacyChainInbounds idempotently migrates legacy chain inbounds that
// still store their upstream proxy inline in chain_outbound_uri (with empty
// outbound_tag) into dedicated rows in the outbounds table managed by
// contracts.OutboundManagedByChainInbound.
//
// If the schema predates v23 (missing outbounds table or inbounds.outbound_tag
// column), it returns (0, nil) without modifying the database.
func (m *StoreManager) MigrateLegacyChainInbounds() (int, error) {
	m.migrateMu.Lock()
	defer m.migrateMu.Unlock()

	sqlDB := m.db.DB()

	// Gracefully skip on schemas older than v23.
	var tbl string
	if err := sqlDB.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='outbounds'`).Scan(&tbl); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil
		}
		return 0, fmt.Errorf("chain_migration: check outbounds table: %w", err)
	}
	hasOutboundTag, err := tableHasColumn(sqlDB, "inbounds", "outbound_tag")
	if err != nil {
		return 0, fmt.Errorf("chain_migration: check inbounds.outbound_tag column: %w", err)
	}
	if !hasOutboundTag {
		return 0, nil
	}

	tx, err := sqlDB.Begin()
	if err != nil {
		return 0, fmt.Errorf("chain_migration: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	type legacyRow struct {
		tag              string
		containerType    string
		chainOutboundURI string
		remark           string
		chainRefJSON     string
	}
	rows, err := tx.Query(`
		SELECT tag, container_type, chain_outbound_uri, remark, chain_ref_json
		FROM inbounds
		WHERE inbound_type = 'chain' AND outbound_tag = '' AND chain_outbound_uri != ''
		ORDER BY container_type ASC, tag ASC
	`)
	if err != nil {
		return 0, fmt.Errorf("chain_migration: query legacy chain inbounds: %w", err)
	}
	var legacy []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.tag, &r.containerType, &r.chainOutboundURI, &r.remark, &r.chainRefJSON); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("chain_migration: scan legacy chain inbound: %w", err)
		}
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("chain_migration: iterate legacy chain inbounds: %w", err)
	}
	_ = rows.Close()

	if len(legacy) == 0 {
		return 0, nil
	}

	normCT := func(raw string) string {
		if ct := string(contracts.NormalizeContainerType(raw)); ct != "" {
			return ct
		}
		return raw
	}

	existing := make(map[string]map[string]bool)
	obRows, err := tx.Query(`SELECT container_type, tag FROM outbounds`)
	if err != nil {
		return 0, fmt.Errorf("chain_migration: query existing outbounds: %w", err)
	}
	for obRows.Next() {
		var ctRaw, tag string
		if err := obRows.Scan(&ctRaw, &tag); err != nil {
			_ = obRows.Close()
			return 0, fmt.Errorf("chain_migration: scan existing outbound: %w", err)
		}
		ct := normCT(ctRaw)
		if existing[ct] == nil {
			existing[ct] = make(map[string]bool)
		}
		existing[ct][tag] = true
	}
	if err := obRows.Err(); err != nil {
		_ = obRows.Close()
		return 0, fmt.Errorf("chain_migration: iterate existing outbounds: %w", err)
	}
	_ = obRows.Close()

	now := time.Now().Unix()
	for _, r := range legacy {
		ct := normCT(r.containerType)
		obTag := contracts.DeriveChainOutboundTag(r.tag, func(cand string) bool {
			return existing[ct][cand]
		})
		if existing[ct] == nil {
			existing[ct] = make(map[string]bool)
		}
		existing[ct][obTag] = true

		obRemark := strings.TrimSpace(r.remark)
		if obRemark == "" {
			if u, parseErr := url.Parse(strings.TrimSpace(r.chainOutboundURI)); parseErr == nil {
				obRemark = strings.TrimSpace(u.Fragment)
			}
		}

		if _, err := tx.Exec(`
			INSERT INTO outbounds (
				container_type, tag, uri, remark, chain_ref_json, managed_by, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, ct, obTag, r.chainOutboundURI, obRemark, r.chainRefJSON, contracts.OutboundManagedByChainInbound, now, now); err != nil {
			return 0, fmt.Errorf("chain_migration: insert outbound (%s, %s): %w", ct, obTag, err)
		}

		if _, err := tx.Exec(`
			UPDATE inbounds
			SET container_type = ?, outbound_tag = ?, chain_outbound_uri = '', chain_ref_json = '', updated_at = datetime('now')
			WHERE tag = ?
		`, ct, obTag, r.tag); err != nil {
			return 0, fmt.Errorf("chain_migration: update inbound %q: %w", r.tag, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("chain_migration: commit tx: %w", err)
	}

	log.Info("migrated legacy chain inbounds to outbounds table", "count", len(legacy))
	return len(legacy), nil
}

func tableHasColumn(sqlDB *sql.DB, table, column string) (bool, error) {
	rows, err := sqlDB.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
