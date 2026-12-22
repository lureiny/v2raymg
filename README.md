# v2raymg

Proxy node management tool that orchestrates multiple proxy kernels (xray / hysteria / snell / mihomo / singbox). Supports multi-node peer-to-peer cluster deployment with SQLite-backed container and inbound state persistence.

## Architecture

- **Peer-to-Peer Cluster Nodes (`end_node`)** — each node runs proxy containers, exposes the HTTP management API (and optional embedded `/mcp` server), and discovers/syncs cluster state with peer nodes over gRPC.

## Supported Proxy Kernels

| Kernel   | Container  | Protocols (MVP) | Notes |
|----------|------------|-----------------|-------|
| xray     | `xray`     | VLESS / VMess / Trojan / Shadowsocks / SOCKS5 / HTTP (plus Reality, ws/grpc/httpupgrade/xhttp transports) | Primary kernel, supports `direct` and `chain` inbounds |
| hysteria | `hysteria` | Hysteria2 (UDP) | Single-inbound specialization (`Mode A`) |
| snell    | `snell`    | Snell v5 (default `v5.0.1`) | Single-inbound kernel (`Mode A`) |
| mihomo   | `mihomo`   | VLESS / VMess / Trojan / Shadowsocks / Hysteria2 / TUIC / AnyTLS | Shared-credential listener per inbound; user-level isolation via the forward layer; supports `direct` and `chain` inbounds. Tracks MetaCubeX/mihomo Alpha |
| singbox  | `singbox` (alias `sing-box`) | VLESS / VMess / Trojan / Shadowsocks (+ ShadowTLS v1–v3) / Hysteria2 / TUIC / AnyTLS | Mode B multi-inbound container; supports `direct` and `chain` inbounds; pre-flight `sing-box check`, atomic `0600` config write, and graceful restart with rollback. Tracks `SagerNet/sing-box` releases; see [`docs/singbox-container.md`](docs/singbox-container.md) |

All kernels plug into the same Container abstraction (`pkg/proxy/core/container`), share the forward layer for user-facing ports (`pkg/proxy/forward`), support dynamic runtime enable/disable via `PUT /api/containers/:type` (persisted in SQLite `container_states`), and are driven by the same HTTP / RPC / MCP / subscription / updater surface. Adding a new kernel follows the three principles in [`docs/container-design-principles.md`](docs/container-design-principles.md).

## Quick Start

1. Copy and edit the configuration template:

```bash
cp config/config.example.yaml config.yaml
# Edit config.yaml with your settings
```

2. Build:

```bash
make build
# or: go build -o bin/v2raymg .
```

3. Run:

```bash
./bin/v2raymg server --conf config.yaml
```

## CLI

```bash
# Start server
v2raymg server --conf config.yaml

# Interactive management CLI
v2raymg cli --conf .v2raymg-tools.yaml
```

The interactive CLI provides commands for node, container (`ListContainers`, `SetContainerEnabled`), user, inbound (`FastAddInbound -outbound_tag`, `GetInbound -container`, `DeleteInboundByName -tag [-force] [-delete_outbound]`, `SetInboundGroups`, chain/group options), outbound (`ListOutbounds`, `AddOutbound`, `UpdateOutbound`, `DeleteOutbound`), routing rules (`ListRoutingRules`, `AddRoutingRule`, `UpdateRoutingRule`, `DeleteRoutingRule`, `RefreshRoutingRules`), certificate, and statistics management with auto-completion.

## HTTP API

Public routes (`/sub`, `/api/login`, `/api/authHysteria2`, `/help/*`) do not require authentication. `/api/metrics` requires the static admin `X-Token` header only (Bearer JWT is rejected). All other `/api/*` and `/mcp` routes require JWT (`Authorization: Bearer <token>`) or `X-Token` header. See [`docs/http-api-reference.md`](docs/http-api-reference.md) for the complete request/response specification.

### Public (No Auth)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/sub` | Get proxy subscription (supports user/tag/protocol/SNI filters) |
| POST | `/api/login` | User login (returns JWT) |
| POST | `/api/authHysteria2` | Hysteria2 auth service |
| GET | `/help/*` | API help |

### User Routes (Authenticated)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/user` | List all users |
| GET | `/api/profile` | Get current user profile |
| PUT | `/api/profile/password` | Change password |
| POST | `/api/user/reset-token` | Reset auth token |
| POST | `/api/sub/once` | Create node-local one-time subscription token (JWT only, self-only) |
| GET | `/api/sub/once` | List caller's active one-time subscription token metadata (JWT only, self-only) |
| DELETE | `/api/sub/once/:id` | Revoke caller's unconsumed one-time subscription token (JWT only, self-only) |
| POST | `/api/rotateInboundPort` | Rotate inbound port |
| POST | `/api/rotateAllPorts` | Rotate all ports |
| POST | `/api/logout` | Logout |
| GET | `/api/status` | Get node status |

### Admin — User Management

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/user` | Add user |
| PUT | `/api/user` | Update user password/expiry |
| DELETE | `/api/user` | Delete user |
| POST | `/api/user/reset` | Reset user proxy key |
| POST | `/api/user/reset-traffic` | Reset user cumulative persistent traffic counters |
| PUT | `/api/user/:name/role` | Set user role |
| PUT | `/api/user/:name/bandwidth` | Set user bandwidth limit |
| PUT | `/api/user/:name/client-limit` | Set user client limit |

### Admin — Inbound Management

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/inbound` | Get unified inbound detail (`Detail` / `[]Detail`) across containers (includes `outbound_tag`, `chain_ref`; supports `src_tag` & `container` filters) |
| POST | `/api/inbound` | Add inbound (raw JSON, `xray` only) |
| GET | `/api/inbounds` | List all inbounds across containers (with `inbound_type`, `groups`, `outbound_tag`, `chain_ref`, redacted chain summary) |
| PUT | `/api/inbounds/groups` | Dynamically update inbound allowed user `groups` without restart |
| DELETE | `/api/inbounds` | Delete inbound by `container` + `name` (`force` for referenced exit inbounds; `delete_outbound` to also remove bound outbound & revoke relay, default preserves) |
| POST | `/api/inbound/fast` | Quick add inbound (`direct`/`chain`, `chain_uri`, `chain_target`, or existing `outbound_tag`, returning `outbound_tag` for chain inbounds) |

### Admin — Outbound Management

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/outbounds` | List outbounds across `xray` / `mihomo` / `singbox` (redacted summaries, `managed_by`, no raw `uri`) |
| POST | `/api/outbounds` | Add standalone outbound (external `uri` or cluster-internal `chain_target`) |
| PUT | `/api/outbounds/:tag` | Update outbound (cascades old relay revoke when `chain_ref` changes) |
| DELETE | `/api/outbounds/:tag` | Delete outbound (`409` if still referenced by active inbounds or enabled/disabled routing rules; cascades relay revoke when `chain_ref` is present) |

### Admin — Routing Rules

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/routing/rules` | List server-side routing rules across `xray` / `mihomo` / `singbox` with remote status |
| POST | `/api/routing/rules` | Add routing rule (`enabled` defaults to `true`, `priority` defaults to `100`) |
| PUT | `/api/routing/rules/:tag` | Update routing rule (`enabled` defaults to `true`, `priority` defaults to `100`) |
| DELETE | `/api/routing/rules/:tag` | Delete routing rule |
| POST | `/api/routing/rules/refresh` | Manually refresh remote routing rule lists (`target`, `container`, `tag` optional) |

### Admin — Node & Cluster

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/node` | Get all cluster nodes (`node_id`, `duplicate_name`, `groups`) |
| GET | `/api/containers` | List node containers, chain capability, and runtime states (supports `include_disabled`) |
| PUT | `/api/containers/:type` | Dynamically enable or disable a container (persisted in SQLite `container_states`) |
| GET | `/api/node/:name/groups` | Get node groups (cluster mode) |
| PUT | `/api/node/:name/groups` | Set node groups (cluster mode) |
| PUT | `/api/pingCheck` | Enable/disable ping checking |

### Admin — Certificate Management

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/getCerts` | List available certificates |
| POST | `/api/cert` | Request new certificate |
| POST | `/api/cert/transfer` | Transfer cert to remote node |
| DELETE | `/api/cert` | Delete certificate |

### Admin — Operations & MCP

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/update` | Update proxy binary version |
| GET | `/api/metrics` | Prometheus metrics endpoint (when `enable_prometheus: true`; `X-Token` only, rejects JWT) |
| POST/GET/DELETE | `/mcp` | Embedded stateless MCP server (when `end_node.mcp.enabled: true`) |

## Embedded MCP Server

v2raymg includes an embedded **Stateless Streamable HTTP MCP server** mounted at `/mcp` on the HTTP management server (disabled by default via `end_node.mcp.enabled: false`, and read-only by default via `end_node.mcp.read_only: true`). It shares the same `Endpoint` execution functions, authentication (`X-Token` / `Bearer JWT`), and role isolation as the HTTP API, while automatically redacting `auth_token` fields (`list_users`/`get_profile`/`reset_auth_token`), secret/key/seed/password fields in `get_inbound` (`SanitizeDetailJSONForMCP`), and `chain_uri` secrets in `list_inbounds`.

See [`docs/mcp-guide.md`](docs/mcp-guide.md) for configuration, client setup, RBAC rules, secret redaction scope, the full 41-tool reference, and developer extension instructions.

## Configuration

See [`config/config.example.yaml`](config/config.example.yaml) for the full configuration reference.
