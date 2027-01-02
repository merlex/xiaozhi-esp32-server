# xiaozhi-go

**English** | [Русский](README.ru.md)

Lightweight Go backend for **xiaozhi-esp32** devices: OTA, WebSocket, embedded MQTT+UDP gateway, VAD → ASR → LLM → TTS → Opus/PCM voice pipeline, built-in admin UI, and YAML configuration.

This project is a clean-room, pure-Go (no CGO) rewrite of the [xinnan-tech/xiaozhi-esp32-server](https://github.com/xinnan-tech/xiaozhi-esp32-server) backend designed to minimize memory footprint and simplify deployment on Raspberry Pi / mini-PCs (1–5 devices). Its protocol is compatible with the xiaozhi-esp32 firmware (OTA + WebSocket `/xiaozhi/v1/` + MQTT+UDP following the `xiaozhi-mqtt-gateway` protocol).

## Features (MVP)

- **Transports:** WebSocket `/xiaozhi/v1/` (`opus` and `pcm` formats, Binary Protocol v1/v2/v3 selected by `Protocol-Version`/`hello.version`, server advertises `websocket.version` in OTA) and an embedded MQTT+UDP gateway running in the same process (AES-128-CTR, `nonce`/`connectionId`, sequence filtering, UDP probe v2).
- **OTA:** `POST /xiaozhi/ota/` returns `websocket{url,token,version}` (version from `server.ws_protocol_version`: 1, 2 or 3) or `mqtt{...}` configuration, parses `Accept-Language`, `partition_table`, `protocol.features`, `User-Agent`, and `minimum_free_heap_size` (string or number). Optional device activation v1 (6-digit code) / v2 (eFuse `HMAC-SHA256`, `POST /xiaozhi/ota/activate`, modes `code` | `hmac_auto` | `strict_v2`, env `XIAOZHI_OTA_HMAC_MASTER_KEY`, WS `403` / MQTT `CONNACK 5` enforcement) and streaming firmware/assets hosting (`/xiaozhi/ota/firmware/<32 hex>.bin`, `/xiaozhi/ota/assets/<32 hex>.bin`, one-shot `force: 1`, `self.assets.set_download_url`) are managed via the `OTA & Activation` admin tab and `/admin/api/ota/*`. WebSocket auth uses upstream HMAC tokens (`<base64url(HMAC-SHA256)>.<ts>`); when `mqttudp.signature_key` is set, the MQTT password is `Base64(HMAC-SHA256(key, client_id|username))`. WS and MQTT auth can be toggled independently.
- **Voice pipeline:** Energy-based VAD (pure Go, sample-based thresholds for any frame duration), speech segmentation, ASR, streaming LLM (OpenAI-compatible SSE), sentence-level TTS, configurable output `audio.output_sample_rate` (16000 or 24000) and `audio.frame_duration_ms` (20/40/60): 16 kHz SILK WB or 24 kHz SWB CELT via `pion/opus` (pure Go, RFC 6716 Code 0/2/3), or raw PCM. No CGO, ffmpeg, or Python required.
- **MCP & assistant tools (opt-in via `mcp.enabled: true`):** OpenAI-compatible streaming function calling (`delta.tool_calls`), stdio and Streamable HTTP/SSE MCP clients, xiaozhi device MCP over WS and MQTT+UDP (modern `2026-07-28` `server/discover`/`_meta`/`ttlMs` with safe `-32601` fallback to legacy `2024-11-05`, `withUserTools: false` for the LLM catalog, connection-level MQTT warmup for idle devices), camera/Vision (`vision.*`, `POST /xiaozhi/vision/explain` with OpenAI-compatible VLM or external Vision service via `provider: external`), built-in `weather` (Open-Meteo), `news` (RSS/Atom), optional `search` (Tavily via `XIAOZHI_TOOLS_SEARCH_API_KEY`, or Yandex Cloud Search API v2 via `XIAOZHI_TOOLS_SEARCH_API_KEY` + `tools.search.folder_id` / `XIAOZHI_TOOLS_SEARCH_FOLDER_ID`), and online radio (`play_radio`/`stop_media` via RadioBrowser). Security: allowlist (exact or trailing `*`), voice `confirm` with strict full-phrase matching, secret masking for `mcp.servers[].env/headers` and `vision.openai.extra_headers`, no logging of tool args/results/photos/tokens, and SSRF protection inside `DialContext` (`Proxy: nil`).
- **Online radio (`media.enabled: true`):** Server-side MP3 streaming → negotiated output PCM rate/frame duration → existing `outQueue`/`audioSender` (Opus SILK/CELT or WS PCM) inside the open audio channel (works identically on WS and MQTT+UDP, no `notify`/HTTP Ogg endpoint).
- **Interruption:** Explicit `abort` from the device and **ASR barge-in** (`chat.barge_in: asr`), plus optional early VAD barge-in (`chat.barge_in: vad`) in `listen.mode: "realtime"` for full-duplex devices with device or pure-Go server AEC (`audio.aec.enabled: true`, synced by timestamp over WS v2 and MQTT+UDP). Disable with `chat.barge_in: none`; inactive in `manual` mode. Uses the hybrid late-abort window (`chat.abort_late_window`, default `500ms`) after barge-in in `phaseThinking`; outside the window or in tool/confirm/radio phases, `abort` cancels immediately; idle `abort` clears pending confirm without `tts stop`.
- **Hi ESP during radio (WHA103):** firmware with `CONFIG_WAKE_WORD_DETECTION_IN_SPEAKING=y` detects Hi ESP locally, sends `abort`, discards queued playback, then enables ordinary listening. Give the command after the popup; `chat.barge_in: none` may remain set. This requires the firmware option, does not enable full-duplex ASR/AEC, and needs acoustic validation on the board. On WHA103 validation at volume 70, speaker playback saturated the microphone (`peak=32768`) and Hi ESP was not reliably detected during radio; button interruption remains the reliable fallback (button `abort` stops the stream, then the next voice command is recognized).
- **Providers:** LLM — any OpenAI-compatible `/chat/completions` streaming API (DeepSeek, Ollama, OpenRouter, OpenAI, etc.); ASR — OpenAI-compatible HTTP (`/audio/transcriptions`) and FunASR Server WebSocket (upstream protocol); TTS — EdgeTTS (free, online) and OpenAI-compatible (`/audio/speech`, `response_format: pcm`).
- **Dialogue memory:** Per-device JSONL history (`data/devices/<device>/history.jsonl`), sliding window by message/character count, and device registry.
- **Device messages, notifications & UI:** Async voice notifications (`type: "notify"` with external `audio_url` or built-in TTS → pure-Go Ogg Opus served at `/xiaozhi/notify/<64 hex>.ogg`), `llm` emotions (21 canonical `noto_emoji.h` emotions, opt-in via `chat.emotions.enabled`), `alert`, `system` (`reboot`), `custom` JSON object payloads, dynamic LVGL CBIN v1 glyph push (`glyph_push.*`, `features.glyph_push`, `hello.text_font`), `abort.reason: "wake_word_detected"`, and configurable `chat.wake_word.mode` (`llm` | `reply` | `ignore`). Push commands deliver to idle MQTT subscribers or active WebSocket sessions without duplication via `/admin/api/devices/{id}/{notify,alert,system,custom,emotion}` and compact action buttons in the device modal. The device modal also exposes user-only MCP administration (`/admin/api/devices/{id}/mcp/{tools,call,snapshot,preview}`): tool list with `user-only`/risk badges, guarded `self.reboot`, `self.upgrade_firmware`/`self.assets.set_download_url` (base-YAML `mcp.device.allow_firmware_tools`, default `false`), screen info/snapshot/preview via temporary devmedia upload/preview URLs, and generic JSON invocation for board-specific tools.
- **Built-in admin UI:** `/admin/` (HTML + JSON API protected by a Bearer token) — status, RSS, goroutines, stage metrics, active sessions, registered devices (including `mqtt_connected`, `glyph_push`, `text_font`, and device push actions), secret-masked config, provider connectivity test, and hot-reload for safe settings.
- **Observability:** Structured `slog` logging, per-stage timings, and error/drop counters.

Out of scope for MVP (Phase 2, see plan): local ASR/TTS/vision models (built-in Vision uses an OpenAI-compatible multimodal endpoint), RAG, voiceprint, voice cloning, device-to-device calls, CELT 48 kHz / 20 ms, local/online music catalogs, external MCP endpoint, and Java/Vue management console. Server-side AEC is pure Go and opt-in; acoustic tuning, Opus Code 2/3 decoding, generated Ogg Opus `notify` playback, emotions, and full-bundle CBIN `glyph_push` still require validation on physical ESP32 hardware.

## Quick Start

Requires Go 1.26+ (or a prebuilt binary/container). Go module: `github.com/merlex/xiaozhi-esp32-server`.

```bash
cp configs/config.example.yaml configs/config.yaml
# fill in provider API keys/URLs (or set XIAOZHI_*_API_KEY env vars)
go run ./cmd/xiaozhi-go -config configs/config.yaml
```

Or using `Makefile` (run `make help` for the full list of targets):

```bash
make run          # creates configs/config.yaml from the example if missing and starts the server
make build        # builds binary into dist/xiaozhi-go (CGO_ENABLED=0)
make check        # fmt-check, vet, lint, test (-race), build
```

The server listens on:
- HTTP `0.0.0.0:8003` — OTA `/xiaozhi/ota/`, `/healthz`, admin UI `/admin/`;
- WebSocket `0.0.0.0:8000` — `/xiaozhi/v1/`;
- MQTT `0.0.0.0:1883` and UDP `0.0.0.0:8884` — when `mqttudp.enabled: true`.

Set the firmware OTA URL to `http://<server-ip>:8003/xiaozhi/ota/` — devices will automatically receive `websocket.url` or `mqtt` parameters.

To test without hardware, use the device simulator (generates a tone or reads a WAV file):

```bash
go run ./examples/simdevice -ota http://127.0.0.1:8003/xiaozhi/ota/ -device-id aa:bb:cc:dd:ee:ff -transport auto
go run ./examples/simdevice -ota http://127.0.0.1:8003/xiaozhi/ota/ -text "hello" -transport ws
# Optional flags: -abort-reason wake_word_detected, -glyph-push, -text-font-bundle noto-v1
```

### Example Configuration (API-only, no local models)

```yaml
llm:
  provider: openai
  openai:
    base_url: "https://api.deepseek.com/v1"   # or http://127.0.0.1:11434/v1 (Ollama)
    api_key: "..."
    model: "deepseek-chat"
asr:
  provider: openai_http                        # or funasr_ws
  openai_http:
    base_url: "https://api.openai.com/v1"
    api_key: "..."
    model: "whisper-1"
tts:
  provider: edge                               # free, online; or openai
  fallback_provider: ""                        # optional: "openai" to fall back when Edge fails
  edge:
    voice: "en-US-JennyNeural"                 # or ru-RU-SvetlanaNeural, zh-CN-XiaoxiaoNeural, etc.
    max_concurrency: 2                         # max parallel Edge TTS websocket connections (process-wide)
    max_retries: 2                             # retries per sentence on transient Edge failures
    retry_backoff: "500ms"                     # initial retry delay (doubles on each retry)
```

EdgeTTS is the free online provider. Because it is shared and rate-limited, the server limits concurrent Edge TTS WebSocket connections process-wide (`tts.edge.max_concurrency`, default `2`) and retries transient failures (`websocket: bad handshake`, `no audio received`, timeouts, 429/5xx) up to `tts.edge.max_retries` times (default `2`) with exponential backoff starting at `tts.edge.retry_backoff` (default `500ms`). A semaphore slot is held only for one sentence synthesis, and waiting respects the turn context, so an aborted reply stops waiting immediately. With 1–5 devices, simultaneous replies queue for roughly 1–2 s at most.

Set `tts.fallback_provider: openai` (with the `tts.openai` section configured) to fall back to an OpenAI-compatible TTS (`/audio/speech`) when Edge still fails after its retries; the fallback synthesizes the same sentence, and if it also fails the sentence is skipped with a warning. Queue waiting time and fallback calls are exposed in `/admin/api/status` as stage metrics `edge_tts_semaphore_wait` and `tts_fallback`.

Before synthesis every sentence is cleaned with `dialog.CleanForTTS`: emoji, markdown formatting, list markers, `*action*` notes and short parenthetical stage directions such as `(улыбается)` / `(smiles)` are removed; sentences without speakable text are skipped. The cleaned text is used for `tts sentence_start` and stored as the assistant turn in dialogue history, so the LLM does not imitate emoji/markdown style. Cleanup is enabled by default and can be disabled with `chat.clean_tts_text: false` (model text is then sent to TTS and stored in history unchanged). Keep `chat.system_prompt` explicit about plain speakable text (see `configs/config.example.yaml`).

See [`configs/config.example.yaml`](configs/config.example.yaml) for the full list of annotated options.

When functions are available and the last input is a user message, the OpenAI
client adds a request-local reminder to execute actions through tool calls and
ground success claims in tool results. It is not stored in dialogue history or
added after tool results. This reduces imitation of old unverified action claims;
tool selection still depends on the model and is not guaranteed by the reminder.

### MQTT+UDP

```yaml
mqttudp:
  enabled: true
  mqtt_listen: "0.0.0.0:1883"
  mqtt_external_host: "192.168.1.50"      # host advertised to devices
  mqtt_external_port: 1883
  udp_listen: "0.0.0.0:8884"
  udp_external_host: "192.168.1.50"
  udp_external_port: 8884
  signature_key: "change-me-long-random"  # enables MQTT password verification
  udp_probe:
    enabled: true
```

When `mqttudp` is enabled, OTA returns an `mqtt` block (`endpoint`, `client_id`, `username`, `password`, `publish_topic=device-server`, `subscribe_topic=devices/p2p/<mac>`), while WebSocket remains reachable directly.

### Built-in Admin UI

Set `admin.enabled: true` and configure `admin.token` (or the `XIAOZHI_ADMIN_TOKEN` env var). Open `http://<server>:8003/admin/` and enter the token — it is stored in `sessionStorage` and sent only via `Authorization: Bearer` to `/admin/api/*`.

The embedded tabbed admin UI (Russian/English switcher stored in `localStorage`, extensible via `internal/admin/web/assets/i18n/`, no external CDN, single pure-Go binary) includes:
- **Обзор** (Overview) — uptime, RSS/heap/goroutines since startup, online devices & active sessions, provider probe, YAML reload.
- **Настройки сервера** (Server Config) — read-only structured view of all sections (including `vision.*`) with masked secrets and headers/extra_headers, origin badges (`default`/`yaml`/`overlay`/`env`), and startup-captured vs reloadable/restart-required badges.
- **Навыки и расширения** (Skills & Extensions) — unified list and **«Добавить элемент»** workflow for RSS/Atom news feeds, local MP3 radio stations (`media.stations` + `media.radio_browser_enabled` fallback), Open-Meteo weather, Tavily/Yandex search, and HTTP MCP connections (`stdio` servers are read-only via base YAML per Q3). Includes draft diagnostics (`POST /admin/api/settings/test`) without saving or returning secrets, secret `keep/set/delete` controls, and revision conflict (`409`) recovery: the panel reloads fresh settings and reapplies the user's draft via keyed operations (`feed_ops`/`station_ops`, field-level MCP patches) without overwriting concurrent changes.
- **Устройства** (Devices) — known vs online vs idle MQTT devices (`MQTT: N` counters on Overview and Devices), OTA model/firmware metadata (only actually supplied values, never defaults), `hello` audio/capability metadata (including `glyph_push`, `mcp_20260728`, `mcp_protocol_version`, `vision_capable`, and `text_font`), inline device command forms (`notify` text/`audio_url`/`force`, `alert`, `emotion`, `custom`, `reboot`) with status feedback directly inside the modal, MCP tools panel (transport/protocol/Vision badges, `allow_firmware_tools`, `user-only`/risk/enabled badges, expandable argument schema) with snapshot/preview/firmware guard (`mcp.device.allow_firmware_tools`) and generic JSON invocation, active sessions with `config_revision`, and per-session/global reconnect actions (`POST /admin/api/sessions/disconnect`, `POST /admin/api/sessions/{id}/disconnect`) so devices can pick up updated settings immediately.
- **Журнал** (Events) & **Статистика** (Statistics) — bounded structured diagnostic events (no dialogue text, audio, tool arguments, or secrets) and UTC hourly aggregates with `requested`/`effective` boundaries, retention (`7 days` / `100 MiB` default, configurable under `observability.*`), and drop/completeness indicators.

Settings saved via the panel are stored atomically in `admin.settings_file` (`data/admin/settings.yaml` by default, mode `0600`) without modifying the base YAML (works with Docker `:ro` config mounts). Precedence: `defaults -> base YAML -> overlay -> XIAOZHI_* env -> Validate`. Changes apply to **new sessions**; existing sessions retain their previous snapshot via reference-counted `runtime.Provider.Acquire()`. If the overlay file becomes corrupted, the server fails explicitly with a recovery message (restore from backup or remove the broken file and reload); `-healthcheck` reads the base YAML only.

Full API contract: [`docs/ADMIN_API.md`](docs/ADMIN_API.md).

Editable endpoint URLs reject embedded usernames/passwords, including in base YAML and overlays; move MCP authentication to secret `headers.Authorization`. Event pagination stays stable as the journal grows, and statistics read a consistent snapshot during disk flushes. TTS errors/timeouts count as failed/timed-out turns even if later sentences succeed or the turn resumes after confirmation.

## Deploying to Raspberry Pi

Cross-compile without CGO (`arm64` / `armv7`) directly or via `make build-arm64` / `make build-armv7`:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/xiaozhi-go-linux-arm64 ./cmd/xiaozhi-go
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o dist/xiaozhi-go-linux-armv7 ./cmd/xiaozhi-go
```

Systemd installation example:

```bash
sudo useradd -r -s /usr/sbin/nologin xiaozhi
sudo mkdir -p /opt/xiaozhi-go/configs /opt/xiaozhi-go/data
sudo cp dist/xiaozhi-go-linux-arm64 /opt/xiaozhi-go/xiaozhi-go
sudo cp configs/config.example.yaml /opt/xiaozhi-go/configs/config.yaml   # edit as needed
sudo cp deploy/xiaozhi-go.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now xiaozhi-go
```

Docker Compose (recommended — starts `xiaozhi-go` together with a local OpenAI-compatible Whisper server):

```bash
cp configs/config.example.yaml configs/config.yaml
cp .env.example .env   # optional: ports, Whisper model, and XIAOZHI_* secrets
make docker-up         # or: docker compose up -d --build
make docker-logs       # follow container logs
make docker-ps         # status and healthcheck
make docker-down       # stop and remove containers
```

By default, Compose starts `whisper` (`ghcr.io/speaches-ai/speaches:latest-cpu`) on `127.0.0.1:8001` (`http://whisper:8000/v1` inside the Compose network) with model weights persisted in the `whisper-cache` volume, and overrides `xiaozhi-go`'s ASR settings to point to it. Customize the model via `XIAOZHI_WHISPER_MODEL` (default `Systran/faster-whisper-small`) and optionally set `XIAOZHI_ASR_LANGUAGE` (e.g. `ru`, `en`). To use an external ASR provider from `configs/config.yaml` instead, set `XIAOZHI_ASR_BASE_URL=` and `XIAOZHI_ASR_MODEL=` (empty) in `.env`.

Plain Docker:

```bash
make docker-build      # or: docker build -t xiaozhi-go:latest .
docker run -d --name xiaozhi-go -p 8003:8003 -p 8000:8000 -p 1883:1883 -p 8884:8884/udp \
  -v $PWD/configs/config.yaml:/app/configs/config.yaml:ro -v xiaozhi-data:/app/data xiaozhi-go:latest
```

The image includes a built-in `HEALTHCHECK` using the `-healthcheck` flag (checks `/healthz` without `curl` or `wget`).

## Testing and Benchmarks

```bash
make test         # go test -race ./...
make lint         # golangci-lint run ./...
make check        # fmt-check + vet + lint + test + build
make bench        # benchmarks
make test-load    # load test (Q9 methodology, WS + MQTT+UDP, ~60 s)
```

Or run the commands directly:

```bash
go build ./...
go vet ./...
go test ./... -race
go test ./... -bench=. -benchmem
XIAOZHI_LOAD_TEST=1 go test ./tests/load/ -run TestLoad -v -timeout 300s   # ~60 s, WS + MQTT+UDP
```

Local benchmark results on Apple M2 Max (macOS arm64, mock providers) are in [docs/benchmarks.md](docs/benchmarks.md): idle RSS ≈ 13 MB, 5 concurrent sessions ≈ 29–33 MB, 0 errors across 150 turns, p95 end-to-end turn latency ≈ 122–127 ms (including ~60 ms of mandatory pacing for 2 × 60 ms Opus frames). The load test also measures **WebSocket vs MQTT+UDP** side by side (same pipeline, same mock providers, fresh process per transport): both transports show nearly identical latency and memory on loopback, since the turn is dominated by the shared pipeline and audio pacing. An upstream Docker baseline has not been recorded on this machine yet (see the status section in `docs/benchmarks.md`).

### CI/CD (GitHub Actions)

- [`.github/workflows/ci.yml`](.github/workflows/ci.yml) — runs on pushes to `main`, pull requests, and manual dispatch: checks `gofmt`, `go vet`, `golangci-lint` v2, runs `go test -race` with atomic coverage (publishes Job Summary, `coverage.out`/`coverage.html` artifacts, and a sticky PR comment for non-fork PRs), and verifies pure-Go builds (`linux/amd64`, `linux/arm64`, `linux/armv7`) plus a multi-arch Docker Buildx build (no push).
- [`.github/workflows/release.yml`](.github/workflows/release.yml) — runs on `v*` tags (and `workflow_dispatch`): verifies formatting, lint, and tests, then publishes `linux/amd64`, `linux/arm64`, and `linux/armv7` tarballs with `checksums.txt` to GitHub Releases and pushes a multi-arch Docker image (`linux/amd64`, `linux/arm64`, `linux/arm/v7`) to `ghcr.io/merlex/xiaozhi-esp32-server`. Manual runs upload binary artifacts and only push the Docker image when `push_image` is enabled.

## Documentation

- [`docs/PROTOCOL.md`](docs/PROTOCOL.md) — OTA, WebSocket, MQTT+UDP, authentication, turn/abort states, audio formats.
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — components, data flow, turn contexts/generations, memory, reload.
- [`docs/benchmarks.md`](docs/benchmarks.md) — Q9 methodology and results.
- [`docs/tasks/go-xiaozhi-core/`](docs/tasks/go-xiaozhi-core/) — specs, Q&A, plan, review reports, and implementation log.

## Repository Structure

```
cmd/xiaozhi-go/          entrypoint
internal/config/         YAML config, validation, secret masking, reload
internal/logging/        slog setup
internal/protocol/       JSON messages, UDP header, probe v2, OTA
internal/auth/           WS HMAC tokens, MQTT password signing
internal/audio/          pion/opus codec, PCM/resampling/mp3/wav
internal/vad/            energy VAD
internal/asr/            openai_http, funasr_ws
internal/llm/            OpenAI-compatible SSE
internal/tts/            edge-tts-go, OpenAI-compatible TTS
internal/dialog/         sentence splitter, JSONL history
internal/device/         device registry
internal/session/        session state machine and voice pipeline
internal/server/         HTTP (OTA/healthz) and WebSocket
internal/mqttbroker/     minimal embedded MQTT broker (auth, ACL)
internal/mqttclient/     minimal MQTT client (tests, simulator)
internal/mqttudp/        UDP transport (AES-128-CTR, sequence, probe)
internal/admin/          built-in admin UI (HTML + JSON API)
internal/app/            application wiring, reload, admin Backend
examples/simdevice/      device simulator (WS and MQTT+UDP)
tests/e2e/               end-to-end tests through the app
tests/load/              load test / benchmarks (Q9)
```

## Limitations and Security

- This project has not undergone a security audit; for public exposure, enable tokens (`server.auth`, `admin.token`, `mqttudp.signature_key`) and put it behind a firewall/VPN. The admin UI is disabled (404) when no token is configured.
- MQTT+UDP audio is encrypted with AES-128-CTR without authentication (matching the upstream gateway); probe v2 uses HMAC-SHA256.
- Server-side AEC (`audio.aec.enabled: true`) is pure Go (CGO_ENABLED=0) and opt-in. It requires `listen.mode: "realtime"`, `features.aec: true` and a timestamp-capable transport (WS v2 or MQTT+UDP); on WS v1/v3 a warning is logged and audio passes through. Acoustic tuning and RFC 6716 Code 2/3 playback must be validated on physical ESP32 hardware.
- External ASR/LLM/TTS APIs are used at your own discretion; API keys are never logged and are masked in the admin UI.
- EdgeTTS is implemented via `github.com/difyz9/edge-tts-go`; automated tests cover its retry/semaphore logic with a fake stream, while the live Edge service itself requires network access.

## License and Acknowledgments

MIT (see [`LICENSE`](LICENSE)). Wire protocols and configuration layout are based on the MIT-licensed projects [xinnan-tech/xiaozhi-esp32-server](https://github.com/xinnan-tech/xiaozhi-esp32-server) and [xinnan-tech/xiaozhi-mqtt-gateway](https://github.com/xinnan-tech/xiaozhi-mqtt-gateway) (compatible with [78/xiaozhi-esp32](https://github.com/78/xiaozhi-esp32) firmware); no upstream source code was copied.
