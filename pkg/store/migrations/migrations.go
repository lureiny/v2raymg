package migrations

import "github.com/lureiny/v2raymg/pkg/store"

// All contains all schema migrations in version order.
// Version 1: users table for persistent user storage.
// Version 2: inbounds table for persistent inbound storage.
// Version 3: add port_mappings column to users table for port persistence.
// Version 4: drop enable column from users table (user state is active or deleting only).
// Version 5: add lifetime cumulative traffic columns to users table.
var All = []store.Migration{
	{
		Version: 1,
		SQL: `CREATE TABLE IF NOT EXISTS users (
            username                 TEXT PRIMARY KEY,
            password                 TEXT NOT NULL,
            level                    INTEGER NOT NULL DEFAULT 0,
            enable                   INTEGER NOT NULL DEFAULT 1,
            expiry_time              DATETIME,
            traffic_limit            INTEGER NOT NULL DEFAULT 0,
            upload_limit             INTEGER NOT NULL DEFAULT 0,
            download_limit           INTEGER NOT NULL DEFAULT 0,
            bandwidth_upload_bps     INTEGER NOT NULL DEFAULT 0,
            bandwidth_download_bps   INTEGER NOT NULL DEFAULT 0,
            max_clients              INTEGER NOT NULL DEFAULT 0,
            client_recycle_delay_sec INTEGER NOT NULL DEFAULT 0,
            client_drain_sec         INTEGER NOT NULL DEFAULT 0,
            created_at               DATETIME NOT NULL DEFAULT (datetime('now')),
            updated_at               DATETIME NOT NULL DEFAULT (datetime('now'))
        )`,
	},
	{
		Version: 2,
		SQL: `CREATE TABLE IF NOT EXISTS inbounds (
            tag            TEXT PRIMARY KEY,
            container_type TEXT NOT NULL,
            cert_source    TEXT NOT NULL DEFAULT 'none',
            cert_domain    TEXT NOT NULL DEFAULT '',
            native_json    TEXT NOT NULL,
            created_at     DATETIME NOT NULL DEFAULT (datetime('now')),
            updated_at     DATETIME NOT NULL DEFAULT (datetime('now'))
        )`,
	},
	{
		Version: 3,
		SQL:     `ALTER TABLE users ADD COLUMN port_mappings TEXT NOT NULL DEFAULT '{}'`,
	},
	{
		Version: 4,
		SQL: `CREATE TABLE users_new (
            username                 TEXT PRIMARY KEY,
            password                 TEXT NOT NULL,
            level                    INTEGER NOT NULL DEFAULT 0,
            expiry_time              DATETIME,
            traffic_limit            INTEGER NOT NULL DEFAULT 0,
            upload_limit             INTEGER NOT NULL DEFAULT 0,
            download_limit           INTEGER NOT NULL DEFAULT 0,
            bandwidth_upload_bps     INTEGER NOT NULL DEFAULT 0,
            bandwidth_download_bps   INTEGER NOT NULL DEFAULT 0,
            max_clients              INTEGER NOT NULL DEFAULT 0,
            client_recycle_delay_sec INTEGER NOT NULL DEFAULT 0,
            client_drain_sec         INTEGER NOT NULL DEFAULT 0,
            port_mappings            TEXT NOT NULL DEFAULT '{}',
            created_at               DATETIME NOT NULL DEFAULT (datetime('now')),
            updated_at               DATETIME NOT NULL DEFAULT (datetime('now'))
        );
        INSERT INTO users_new SELECT username, password, level, expiry_time,
            traffic_limit, upload_limit, download_limit,
            bandwidth_upload_bps, bandwidth_download_bps,
            max_clients, client_recycle_delay_sec, client_drain_sec,
            port_mappings, created_at, updated_at
        FROM users;
        DROP TABLE users;
        ALTER TABLE users_new RENAME TO users;`,
	},
	{
		Version: 5,
		SQL: `ALTER TABLE users ADD COLUMN traffic_total_uplink INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE users ADD COLUMN traffic_total_downlink INTEGER NOT NULL DEFAULT 0;`,
	},
	{
		Version: 6,
		SQL: `ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'normal';
ALTER TABLE users ADD COLUMN login_password TEXT NOT NULL DEFAULT '';`,
	},
	{
		Version: 7,
		SQL: `CREATE TABLE IF NOT EXISTS cluster_users (
    username TEXT PRIMARY KEY,
    password TEXT NOT NULL,
    expire INTEGER NOT NULL DEFAULT 0,
    role TEXT NOT NULL DEFAULT 'normal',
    target_group TEXT NOT NULL DEFAULT 'default',
    deleted INTEGER NOT NULL DEFAULT 0,
    updated_at_us INTEGER NOT NULL,
    origin_node TEXT NOT NULL,
    hash TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
)`,
	},
	{
		Version: 8,
		SQL:     `CREATE INDEX IF NOT EXISTS idx_cluster_users_target_group ON cluster_users(target_group)`,
	},
	{
		Version: 9,
		SQL:     `CREATE INDEX IF NOT EXISTS idx_cluster_users_updated_at_us ON cluster_users(updated_at_us)`,
	},
	{
		Version: 10,
		SQL:     `CREATE INDEX IF NOT EXISTS idx_cluster_users_group_deleted ON cluster_users(target_group, deleted)`,
	},
	{
		Version: 11,
		SQL: `CREATE TABLE IF NOT EXISTS local_node_groups (
    group_name TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
)`,
	},
	{
		Version: 12,
		SQL: `ALTER TABLE users ADD COLUMN target_group TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN updated_at_us INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN origin_node TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN hash TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_users_target_group ON users(target_group);`,
	},
	{
		Version: 13,
		SQL:     `ALTER TABLE users ADD COLUMN deletion_state TEXT NOT NULL DEFAULT '';`,
	},
	{
		Version: 14,
		SQL:     `ALTER TABLE users RENAME COLUMN password TO auth_token;`,
	},
	{
		Version: 15,
		SQL: `CREATE TABLE IF NOT EXISTS cluster_nodes (
    name       TEXT PRIMARY KEY,
    host       TEXT NOT NULL,
    port       INTEGER NOT NULL,
    created_at INTEGER NOT NULL
)`,
	},
	// Version 16: node identity. The directory used to be keyed by node name,
	// which is a mutable config field — editing it (or the host/port) made a node
	// look like a stranger to its own peers. Identity moves to a persisted random
	// UUID, so any config edit is just an in-place update of an existing entry.
	//
	// cluster_nodes is rebuilt with node_id as the primary key. Existing rows
	// predate the id, so they are drained into cluster_seeds and replayed once at
	// the next boot as address-only bootstrap hints: dropping them outright would
	// leave a node with no static_nodes orphaned on its first restart after the
	// upgrade, which is exactly what persisting the directory exists to prevent.
	{
		Version: 16,
		SQL: `CREATE TABLE IF NOT EXISTS local_node_identity (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    node_id    TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS cluster_seeds (
    host TEXT NOT NULL,
    port INTEGER NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (host, port)
);
INSERT OR IGNORE INTO cluster_seeds (host, port, name) SELECT host, port, name FROM cluster_nodes;
DROP TABLE cluster_nodes;
CREATE TABLE cluster_nodes (
    node_id    TEXT PRIMARY KEY,
    name       TEXT NOT NULL DEFAULT '',
    host       TEXT NOT NULL,
    port       INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);`,
	},

	// A peer's address is not enough to reach it: a node behind a
	// TLS-terminating reverse proxy advertises the proxy's host and port, and
	// dialling that in plaintext fails. The transport therefore has to be stored
	// next to the address, or the first outbound dial after every restart goes
	// out wrong and only recovers when the peer happens to register inbound.
	//
	// Default 0 = plaintext, which is what every row written before this
	// migration meant and what every pre-2.10 peer still advertises.
	//
	// local_secrets holds credentials minted by the process rather than
	// configured, starting with an auto-generated http_token. It is a table
	// rather than a column on local_node_identity because that table is a
	// single-row identity record with a CHECK(id = 1), and secrets are a
	// keyed set that will grow.
	{
		Version: 17,
		SQL: `ALTER TABLE cluster_nodes ADD COLUMN tls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE cluster_seeds ADD COLUMN tls INTEGER NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS local_secrets (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    created_at INTEGER NOT NULL
);`,
	},
	{
		Version: 18,
		SQL: `ALTER TABLE users ADD COLUMN inbound_tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE inbounds ADD COLUMN inbound_type TEXT NOT NULL DEFAULT 'direct';
ALTER TABLE inbounds ADD COLUMN access_tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE inbounds ADD COLUMN chain_outbound_uri TEXT NOT NULL DEFAULT '';
ALTER TABLE inbounds ADD COLUMN remark TEXT NOT NULL DEFAULT '';`,
	},
	{
		Version: 19,
		SQL:     `CREATE TABLE IF NOT EXISTS container_states (container_type TEXT PRIMARY KEY, enabled INTEGER NOT NULL, config_json TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL)`,
	},
	{
		Version: 20,
		SQL: `CREATE TABLE IF NOT EXISTS chain_relays (
    relay_id TEXT PRIMARY KEY,
    container_type TEXT NOT NULL,
    inbound_tag TEXT NOT NULL,
    bind_port INTEGER NOT NULL,
    network TEXT NOT NULL DEFAULT 'tcp',
    auth_token TEXT NOT NULL DEFAULT '',
    source_node_id TEXT NOT NULL DEFAULT '',
    source_node_name TEXT NOT NULL DEFAULT '',
    source_inbound_tag TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_chain_relays_inbound ON chain_relays(container_type, inbound_tag);
ALTER TABLE inbounds ADD COLUMN chain_ref_json TEXT NOT NULL DEFAULT '';`,
	},
	{
		Version: 21,
		SQL: `CREATE TABLE IF NOT EXISTS one_time_sub_tokens (
    id           TEXT PRIMARY KEY,
    username     TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    token_prefix TEXT NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_one_time_sub_tokens_user ON one_time_sub_tokens(username, expires_at);`,
	},
	{
		Version: 22,
		SQL: `CREATE TABLE IF NOT EXISTS outbounds (
    container_type TEXT NOT NULL,
    tag            TEXT NOT NULL,
    uri            TEXT NOT NULL,
    remark         TEXT NOT NULL DEFAULT '',
    chain_ref_json TEXT NOT NULL DEFAULT '',
    managed_by     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL DEFAULT 0,
    updated_at     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (container_type, tag)
);
CREATE INDEX IF NOT EXISTS idx_outbounds_container ON outbounds(container_type);`,
	},
	{
		Version: 23,
		SQL: `ALTER TABLE inbounds ADD COLUMN outbound_tag TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_inbounds_outbound ON inbounds(container_type, outbound_tag);`,
	},
	{
		Version: 24,
		SQL: `CREATE TABLE IF NOT EXISTS routing_rules (
    container_type TEXT NOT NULL,
    tag            TEXT NOT NULL,
    priority       INTEGER NOT NULL DEFAULT 100,
    enabled        INTEGER NOT NULL DEFAULT 1,
    outbound_tag   TEXT NOT NULL,
    inbounds_json  TEXT NOT NULL DEFAULT '[]',
    domain_json    TEXT NOT NULL DEFAULT '[]',
    domain_suffix_json  TEXT NOT NULL DEFAULT '[]',
    domain_keyword_json TEXT NOT NULL DEFAULT '[]',
    ip_cidr_json   TEXT NOT NULL DEFAULT '[]',
    ports_json     TEXT NOT NULL DEFAULT '[]',
    network        TEXT NOT NULL DEFAULT '',
    remote_url     TEXT NOT NULL DEFAULT '',
    remark         TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL DEFAULT 0,
    updated_at     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (container_type, tag)
);
CREATE INDEX IF NOT EXISTS idx_routing_rules_container_prio ON routing_rules(container_type, priority, tag);
CREATE INDEX IF NOT EXISTS idx_routing_rules_outbound ON routing_rules(container_type, outbound_tag);`,
	},
	{
		Version: 25,
		SQL: `CREATE TABLE IF NOT EXISTS bandwidth_limits (
    scope        TEXT NOT NULL,
    target_key   TEXT NOT NULL,
    upload_bps   INTEGER NOT NULL DEFAULT 0,
    download_bps INTEGER NOT NULL DEFAULT 0,
    updated_at   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (scope, target_key)
);
CREATE INDEX IF NOT EXISTS idx_bandwidth_limits_scope ON bandwidth_limits(scope);`,
	},
}
