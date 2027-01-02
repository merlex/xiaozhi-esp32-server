# Admin API & Web Panel Contract (`v1`)

Built-in administration panel served at `/admin/` with Bearer-authenticated JSON API at `/admin/api/*`.
Disabled completely when `admin.enabled` is `false` or `admin.token` is empty.

All `/admin/api/*` routes require:

```http
Authorization: Bearer <admin.token>
```

Failed auth attempts are rate-limited per client IP (10 failures/minute -> `429 Too Many Requests`). Valid tokens are still accepted after failures.

---

## 1. Compatibility Endpoints (Existing)

| Method & Path | Description |
|---|---|
| `GET /admin/api/status` | Process-wide counters & metrics since startup (`uptime_sec`, `goroutines`, `rss_bytes`, `heap_alloc`, `active_sessions`, `total_sessions`, `turns`, `errors`, `stages`, etc.). |
| `GET /admin/api/devices` | Array of known devices sorted by `last_seen` desc. Backward-compatible array shape enriched with `online`, `active_sessions`, `board_model`, `firmware_version`, `last_transport`, `ws_protocol_version`, `last_revision`, `audio_params`, `capabilities`, `ota_updated_at`, `hello_updated_at`. |
| `GET /admin/api/sessions` | Active sessions snapshot (`session_id`, `device_id`, `transport`, `state`, `since`, `last_activity`, `turns`, `config_revision`). |
| `POST /admin/api/sessions/disconnect` | Disconnect all active sessions so devices reconnect with the latest settings snapshot (`{"ok": true, "disconnected": <n>}`). |
| `POST /admin/api/sessions/{id}/disconnect` | Disconnect one active session by `session_id` (`200 {"ok": true}` or `404` if not found). |
| `GET /admin/api/config` | Effective configuration with all secrets masked as `***`. |
| `POST /admin/api/providers/test` | Live probe of LLM / TTS / ASR providers. |
| `GET /admin/api/mcp/servers` | Runtime status of configured MCP servers (`name`, `transport`, `enabled`, `status`, `tool_count`, `error`). |
| `GET /admin/api/mcp/tools` | Currently registered and allowlisted tools. |
| `POST /admin/api/mcp/test` | Invoke a single non-session tool (respects `confirm` and `session_only`). |
| `POST /admin/api/reload` | Reload base YAML + overlay + env atomically (serialized with `PATCH /admin/api/settings`). |

---

## 2. Settings Endpoints

### `GET /admin/api/settings`

Returns editable settings (Q1 scope: `mcp`, `tools`, `media`), current `revision`, field provenance, secret presence flags, and startup-captured read-only parameters. Secrets are **never** returned.

Editable endpoint URLs must not contain userinfo (`user:password@host` or `user@host`), including URLs supplied in base YAML or an existing overlay. Move MCP authentication to secret `headers.Authorization` before reloading an older configuration that used URL credentials. Validation and draft-probe errors never echo the rejected URL.

Response (`200 OK`):

```json
{
  "revision": "a1b2c3d4e5f60708",
  "settings_file": "data/admin/settings.yaml",
  "editable_sections": ["mcp", "tools", "media"],
  "mcp": {
    "enabled": true,
    "max_rounds": 4,
    "tool_timeout": "10s",
    "confirm_timeout": "60s",
    "result_max_bytes": 4096,
    "allowed_tools": ["builtin__weather", "builtin__news"],
    "confirm_tools": [],
    "device": { "enabled": true, "timeout": "5s" },
    "allow_private_endpoints": false,
    "allowed_private_hosts": [],
    "servers": [
      {
        "name": "filesystem",
        "transport": "stdio",
        "enabled": false,
        "read_only": true,
        "source": "yaml",
        "command": "npx",
        "args": ["-y", "..."],
        "cwd": "",
        "env_keys": ["SOME_KEY"],
        "confirm_tools": []
      },
      {
        "name": "search",
        "transport": "http",
        "enabled": true,
        "read_only": false,
        "source": "overlay",
        "url": "https://mcp.example.com/mcp",
        "header_keys": ["Authorization"],
        "confirm_tools": []
      }
    ]
  },
  "tools": {
    "weather": { "default_city": "Москва" },
    "news": { "feeds": ["https://habr.com/ru/rss/news/"], "max_items": 5 },
    "search": {
      "provider": "tavily",
      "api_key_set": true,
      "folder_id": "",
      "base_url": "",
      "allow_private_endpoints": false,
      "allowed_private_hosts": []
    }
  },
  "media": {
    "enabled": true,
    "max_minutes": 30,
    "stream_timeout": "10s",
    "allow_private_streams": false,
    "radio_browser_enabled": true,
    "stations": [
      {
        "id": "jazz-fm",
        "name": "Jazz FM",
        "url": "https://example.com/stream.mp3",
        "aliases": ["джаз"],
        "enabled": true
      }
    ]
  },
  "provenance": {
    "tools.weather.default_city": {
      "origin": "overlay",
      "env_locked": false,
      "applicability": "new_sessions"
    },
    "tools.search.api_key": {
      "origin": "env",
      "env_locked": true,
      "secret_set": true,
      "applicability": "new_sessions"
    }
  },
  "startup_snapshot": {
    "server.http_listen": "0.0.0.0:8003",
    "server.ws_listen": "0.0.0.0:8000",
    "admin.enabled": true,
    "admin.settings_file": "data/admin/settings.yaml",
    "chat.history_dir": "data/devices",
    "chat.registry_file": "data/devices/registry.json",
    "mqttudp.enabled": false,
    "observability.enabled": true,
    "observability.dir": "data/observability",
    "observability.retention_days": 7,
    "observability.max_bytes": 104857600
  }
}
```

### Secret Patch Operation

```json
{ "action": "keep" | "set" | "delete", "value": "..." }
```

- `keep`: preserve existing value from overlay/base YAML (default when omitted).
- `set`: replace with `value`; `value` equal to `"***"` or empty string is rejected (`400 Bad Request`).
- `delete`: explicitly clear the secret in the overlay (does not remove env overrides; if env-locked, returns `400`).

### `PATCH /admin/api/settings`

Applies typed changes to the Q1-editable overlay (`data/admin/settings.yaml`). Max request body: `256 KiB` (`413` if exceeded). Unknown fields rejected (`400`).

Request body:

```json
{
  "expected_revision": "a1b2c3d4e5f60708",
  "reset_fields": ["tools.weather.default_city"],
  "mcp": {
    "enabled": true,
    "max_rounds": 4,
    "tool_timeout": "10s",
    "confirm_timeout": "60s",
    "result_max_bytes": 4096,
    "allowed_tools": ["builtin__weather"],
    "confirm_tools": [],
    "device": { "enabled": true, "timeout": "5s" },
    "servers": [
      {
        "op": "create" | "patch" | "delete",
        "name": "my-mcp",
        "enabled": true,
        "url": "https://mcp.example.com/mcp",
        "headers": {
          "Authorization": { "action": "set", "value": "Bearer ..." },
          "X-Old": { "action": "delete" }
        },
        "confirm_tools": []
      }
    ]
  },
  "tools": {
    "weather": { "default_city": "Санкт-Петербург" },
    "news": {
      "feeds": ["https://example.com/rss.xml"],
      "feed_ops": [
        { "op": "add", "url": "https://example.org/rss.xml" },
        { "op": "remove", "url": "https://old.example/rss.xml" }
      ],
      "max_items": 5
    },
    "search": {
      "provider": "tavily",
      "api_key": { "action": "keep" },
      "folder_id": "",
      "base_url": ""
    }
  },
  "media": {
    "enabled": true,
    "max_minutes": 30,
    "stream_timeout": "10s",
    "radio_browser_enabled": true,
    "stations": [],
    "station_ops": [
      { "op": "create", "id": "jazz-fm", "name": "Jazz FM", "url": "https://example.com/stream.mp3", "aliases": ["джаз"], "enabled": true },
      { "op": "update", "id": "rock-fm", "enabled": false },
      { "op": "delete", "id": "old-fm" }
    ]
  }
}
```

Keyed collection operations (`tools.news.feed_ops`, `media.station_ops`) preserve concurrent changes from other tabs: they are applied to the effective list resolved from base YAML + overlay (or to the full `feeds`/`stations` array if it is supplied in the same request). Stable identities are the feed URL and station ID. `feed_ops` supports `add` and `remove`; `station_ops` supports `create`, `update` (only supplied non-null fields are applied), and `delete`. Unknown/invalid IDs, duplicate adds/creates, or operations on missing items return `400` with `field_errors`; full `feeds`/`stations` replacement remains backward-compatible.

On `409 Conflict`, the panel reloads `GET /admin/api/settings`, keeps the user's draft, reapplies only the fields/items the user changed as keyed operations on top of the fresh data (or field-level patches for scalars and MCP servers), and reports which fields were also changed in another tab. A semantic conflict (for example, editing a feed or station removed in the other tab) leaves the draft in the form with a warning.

Execution sequence:
1. Acquire `cfgMu` (serialized with `POST /admin/api/reload`).
2. Verify `expected_revision` matches current revision (otherwise `409 Conflict` with `current_revision`).
3. Apply patch to candidate overlay, enforce Q3 invariants (stdio servers strictly read-only, HTTP cannot become stdio), apply env overrides, validate candidate config.
4. `runtime.Prepare(...)` — local construction only, **zero** MCP subprocess/HTTP start.
5. `settings.WriteOverlay(...)` — atomic tmp (`0600`) + `fsync` + `rename`.
6. Publish new runtime snapshot via `prov.Swap(deps)` (active sessions keep old snapshot via refcount).
7. Update dynamic `log.level` (unchanged by overlay) and emit `config_change` observability event (revision + changed field names, never secrets).
8. Start MCP activation asynchronously after publish (`deps.Activate(...)`). Temporarily offline MCP servers do **not** roll back or fail the save; their runtime status reports `pending`/`error`/`reconnecting`.

Error responses: `400` (`field_errors`), `401`, `409` (`current_revision`), `413`, `500` (sanitized message, no config/secret leakage).

### `POST /admin/api/settings/validate`

Same request schema as `PATCH /admin/api/settings` (max body `256 KiB`). Validates candidate locally with **no persistence, no MCP start, and no network calls**. Returns `{ "ok": true, "changed_fields": [...] }` or `400` with `field_errors`.

### `POST /admin/api/settings/test`

Runs an explicit, bounded diagnostic probe for **either saved settings or an unsaved draft**. Max request body: `64 KiB`, concurrency limited to `4` parallel probes (`429 Too Many Requests` when busy), hard timeout `15s` tied to `r.Context()`.

Guarantees:
- **Never persists** any draft values to disk or active runtime.
- **Never returns secrets** (API keys, headers, tokens, or URLs with credentials).
- **Never plays audio** on any connected device (radio performs HTTP preflight + initial MP3 decode only).
- **Uses the exact same `netguard` policy** (connect IP validation, `Proxy: nil`, redirects, cross-origin credential stripping) as voice tool execution.
- When secret action is `"keep"` (or omitted), resolves the currently stored secret server-side without sending it back to the browser.

Supported `type` values:
- `news`: `{ "type": "news", "url": "https://..." }` -> `{ "ok": bool, "latency_ms": number, "feed_title": string, "item_count": int, "sample_titles": [string], "error": string }`
- `radio`: `{ "type": "radio", "url": "https://.../stream.mp3" }` -> `{ "ok": bool, "latency_ms": number, "content_type": string, "error": string }`
- `weather`: `{ "type": "weather", "city": "Москва" }` -> `{ "ok": bool, "latency_ms": number, "resolved_place": string, "summary": string, "error": string }`
- `search`: `{ "type": "search", "query": "test", "provider": "tavily", "base_url": "", "folder_id": "", "api_key": {"action": "keep"|"set"|"delete", "value": "..."} }` -> `{ "ok": bool, "latency_ms": number, "provider": string, "result_count": int, "error": string }`
- `mcp`: `{ "type": "mcp", "name": "optional-existing-name", "transport": "http", "url": "https://...", "headers": {"Authorization": {"action": "keep"|"set"|"delete", "value": "..."}} }` -> `{ "ok": bool, "latency_ms": number, "tool_count": int, "sample_tools": [string], "error": string }` (rejects `stdio` with `400`).

---

## 3. Field Applicability Table

| Fields | Applicability | Edited via `/admin/api/settings` |
|---|---|---|
| `mcp.*` (except `allow_private_endpoints`, `allowed_private_hosts`), `tools.*` (except `search.allow_private_endpoints`, `search.allowed_private_hosts`), `media.*` (except `allow_private_streams`) | `new_sessions` | Yes (stdio servers read-only per Q3) |
| `mcp.allow_private_endpoints`, `mcp.allowed_private_hosts`, `tools.search.allow_private_endpoints`, `tools.search.allowed_private_hosts`, `media.allow_private_streams` | `new_sessions` | No (base YAML security policy only) |
| `asr.*`, `llm.*`, `tts.*`, `audio.*`, `chat.system_prompt`, `chat.barge_in`, `chat.clean_tts_text`, `chat.abort_late_window`, `chat.idle_timeout`, `chat.*_timeout`, `chat.max_history_*`, `vad.*`, `log.format`, `server.ws_protocol_version` | `new_sessions` | No (read-only in v1 per Q1; reload via YAML) |
| `log.level`, `server.public_http_url`, `notify.*` | `immediate_global` | No (read-only in v1; hot-reloadable via YAML) |
| `chat.emotions.enabled`, `chat.wake_word.*`, `glyph_push.*` | `new_sessions` | No (read-only in v1; reload via YAML) |
| `server.*` (кроме `server.ws_protocol_version` и `server.public_http_url`), `admin.*`, `mqttudp.*`, `chat.history_dir`, `chat.registry_file`, `observability.*` | `restart_required` | No (startup-captured snapshot) |

> **Note:** Paths configured in `glyph_push.manifests` are not secrets and are visible to authenticated admins in `GET /admin/api/config`.

---

## 4. Network Policies

1. **Public sources** (`tools.news.feeds`, `tools.weather`, `media.stations`, RadioBrowser):
   - HTTP/HTTPS only; `Proxy: nil` (ignores `HTTP_PROXY`/`HTTPS_PROXY`).
   - DNS resolved inside `DialContext` and every IP validated against loopback, RFC1918 private, link-local, multicast, and unspecified ranges; dials validated literal IP directly (anti-DNS-rebinding).
   - Max 3 redirects; scheme re-checked on every hop; `Authorization`, `Cookie`, `Proxy-Authorization`, and custom request headers stripped on cross-origin redirect.
   - `media.allow_private_streams` applies **only** to media stream preflight/playback and never weakens news, weather, search, or MCP policies.
2. **Trusted admin endpoints** (`mcp.servers` HTTP, `tools.search.base_url`):
   - Same scheme, `Proxy: nil`, redirect limit, and cross-origin credential-stripping rules.
   - Private/loopback targets blocked by default unless explicitly permitted in base YAML via `allow_private_endpoints: true` or listed in `allowed_private_hosts` (exact hostname, IP, or CIDR).

---

## 5. Devices Endpoints

- `GET /admin/api/status`: includes `mqtt_connected_devices` (count of authenticated MQTT P2P clients, including idle devices without an active audio session).
- `GET /admin/api/devices`: returns array of known device summaries enriched with `online` (`len(active_sessions) > 0`), `mqtt_connected` (authenticated MQTT client connected for P2P routing on `devices/p2p/<mac_safe>`, even without explicit `SUBSCRIBE` or UDP session), `active_sessions` count, and observed metadata (`capabilities.glyph_push`, `text_font`).
- `GET /admin/api/devices/{id}`: returns full device card (`device`, `online`, `mqtt_connected`, `active_sessions` with `config_revision`) or `404 Not Found`. Device ID lookup normalizes `:` and `_` case-insensitively.
- `POST /admin/api/devices/{id}/notify` (body ≤ 64 KiB): disabled entirely (`400 Bad Request`) when `notify.enabled: false`. Sends `{"type":"notify","audio_url":"...","subtitles":[...]}` to an online device (idle MQTT preferred if connected, otherwise WebSocket — never duplicated). Accepts **exactly one** of:
  - external `audio_url` (`http|https`, no userinfo) + optional `subtitles` (`start_ms >= 0`, non-empty `text`);
  - `text` (≤ 1000 runes, no `subtitles`) — synthesized via TTS (overall synthesis deadline) into mono Ogg Opus and served temporarily at `GET|HEAD /xiaozhi/notify/<64 hex>.ogg` (`Content-Type: audio/ogg`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, `405` on other methods).
  Returns `200 OK` with `{"ok":true,"delivered":true,"transport":"mqtt|websocket","audio_url":"...","expires_at":"...","warning":"..."}` (`expires_at` only for synthesized clips; `warning` only when `force: true` overrides busy state). Returns `409 Conflict` (`{"error":"...","busy":true}`) if the device is in an active voice turn (`thinking`/`speaking`) unless `"force": true`; `404` if offline (or session has no WS sender and no MQTT client); `413` if clip exceeds `notify.max_clip_bytes`; `429` if concurrent synthesis cap is reached; `502` on TTS synthesis error.
- `POST /admin/api/devices/{id}/alert`: requires non-empty strings `status` (≤ 128 runes), `message` (≤ 512 runes), `emotion` (≤ 64 runes, trimmed and lowercased).
- `POST /admin/api/devices/{id}/system`: allows only `{"command":"reboot"}`.
- `POST /admin/api/devices/{id}/custom`: requires JSON object `payload` (≤ 16 KiB).
- `POST /admin/api/devices/{id}/emotion`: requires canonical `emotion` (one of 21 `noto_emoji.h` emotions).

Push commands emit sanitized `device_command` audit events (`stage: "transport"`) without notification text, alert messages, or `custom.payload` bodies.

---

## 6. Observability Endpoints

### `GET /admin/api/events`

Query params:
- `from`, `to` (RFC3339 or unix milliseconds; default: last 24h)
- `device_id`, `session_id`, `level` (`info|warn|error`), `kind` (`session_connect|session_disconnect|turn_start|turn_finish|turn_abort|stage_error|tool_call|radio_start|radio_stop|radio_error|config_change|device_command|wake_word`)
- `limit` (1..200, default 50)
- `cursor` (opaque pagination cursor)

Cursors identify a position counted from the beginning of a segment. New events appended to that segment or a newer segment do not shift subsequent pages; refresh the first page to see them. Cursors from a previous server version may be discarded, in which case pagination restarts at the first page.

A logical turn emits one `turn_start` event; confirm pause/resume reuses the same logical turn ID and does not emit a second `turn_start`. All terminal paths (finish, provider error, abort, LLM timeout, confirm timeout/abort/replace, disconnect during confirm) emit exactly one `turn_finish` or `turn_abort` event and update the turn outcome counters once.

Response (`200 OK`):

```json
{
  "items": [
    {
      "event_id": "1767200000000-42",
      "ts": "2026-12-31T19:00:00Z",
      "level": "info",
      "kind": "turn_finish",
      "device_id": "aa:bb:cc:dd:ee:ff",
      "session_id": "...",
      "turn_id": 3,
      "stage": "llm",
      "duration_ms": 420.5,
      "outcome": "ok",
      "error_code": "",
      "tool_name": "",
      "message": "turn finished"
    }
  ],
  "next_cursor": "...",
  "dropped_events": 0,
  "dropped_aggregates": 0,
  "incomplete": false,
  "available_from": "2026-12-24T19:00:00Z",
  "available_to": "2026-12-31T19:00:00Z"
}
```

### `GET /admin/api/statistics`

Query params:
- `from`, `to` (RFC3339 or unix milliseconds; default: last 24h)
- `device_id` (optional; omitted means server-wide aggregate)
- `bucket` (optional; only `"1h"` supported)

UTC hourly bucket semantics:
- `requested_from` / `requested_to`: echoed verbatim as UTC RFC3339.
- `effective_from`: `requested_from` floored down to the start of its UTC hour.
- `effective_to`: `requested_to` ceiled up to the next UTC hour boundary (half-open interval `[effective_from, effective_to)`).
- `partial_current_bucket`: `true` when `[effective_from, effective_to)` includes the current unfinished UTC hour.
- Latency metrics (`asr`, `llm`, `tts`, `first_audio`, `turn_total`, `tool_call`, `media_stream`): `count`, `avg_ms`, `max_ms` (units: milliseconds).
- Turn outcomes: `turns_ok`, `turns_error`, `turns_aborted`, `turns_timeout`. Confirm-resume is counted as part of the original logical turn (no double counting); each logical turn emits one `turn_start` and one terminal `turn_finish`/`turn_abort`.
- A failed TTS sentence makes the completed logical turn an `error` (`tts_error`); a TTS deadline makes it a `timeout` (`tts_timeout`, taking precedence over other TTS errors). Later successful sentences and confirm-resume do not erase that failure. Explicit abort/disconnect still records an aborted turn.
- Statistics queries read a consistent combination of persisted aggregates and unflushed deltas. A flush cannot temporarily hide or double-count deltas; queries may wait for aggregate disk I/O, while telemetry producers do not take that disk synchronization lock.
- Aggregate durability: a partially failed flush restores only deltas of failed days (successful days are never merged twice). A corrupt `aggregates-YYYYMMDD.json` is quarantined as `aggregates-YYYYMMDD.json.corrupt` instead of being silently overwritten; queries report `incomplete=true` when corrupt/unreadable or disk errors were encountered.

---

## 7. Observability Budgets & Load Acceptance Thresholds

Fixed prior to Stage 5 implementation:

| Parameter | Default / Cap |
|---|---|
| Event queue capacity | `2048` events (non-blocking drop + counter) |
| Flush interval | `5s` (plus bounded flush on shutdown) |
| Disk retention | `7` days OR `100 MiB` total (whichever comes first; configurable) |
| In-memory hourly buckets cap | `168` buckets |
| In-memory device keys per bucket cap | `512` devices (overflow bucketed into `_overflow` + `dropped_aggregates`) |
| In-memory total resident keys cap | `4096` `(bucket, device)` entries |
| In-memory tool keys per device-bucket cap | `64` tools (overflow bucketed into `_other`) |
| Stage / outcome key sets | Fixed enums (`asr`, `llm`, `tts`, `tool`, `media`, `config`, `transport`, `other`; `ok`, `error`, `aborted`, `timeout`) |
| Event message length | Max `256` bytes, no dialogue/audio/tool arguments/secrets |

Load-test acceptance criteria (same environment, `XIAOZHI_LOAD_TEST=1`, 1 and 5 concurrent sessions):
- **0 dropped events** and **0 audio/turn errors** during measured runs.
- **RSS overhead** <= `+30 MiB` relative to baseline.
- **p95 latency regression** (turn total and first audio) <= `+15%` relative to baseline.
