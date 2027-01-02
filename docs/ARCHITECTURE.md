# Архитектура xiaozhi-go

## Обзор

Один статический Go-бинарь (без CGO) содержит:

```
cmd/xiaozhi-go ── internal/app
                    ├── internal/server (HTTP: OTA/healthz/admin + WebSocket /xiaozhi/v1/)
                    ├── internal/mqttudp (встроенный MQTT-брокер + UDP-транспорт)
                    ├── internal/admin (HTML+JSON API, Bearer)
                    └── internal/runtime (атомарный снапшот Deps: Cfg + провайдеры + сторы)
                              │
        ┌─────────────────────┴─────────────────────────┐
        ▼                                               ▼
  internal/session (на сессию)                 провайдеры (stateless)
    ├── internal/audio (pion/opus, PCM, resample, Ogg Opus muxer) ├── internal/asr (openai_http, funasr_ws)
    ├── internal/aec (RefBuffer + pure-Go PBFDAF/MDF, FFT, 64-sample blocks)
    ├── internal/vad (energy)                                     ├── internal/llm (OpenAI-compatible SSE)
    ├── internal/dialog (splitter, emotion, clean, JSONL)         └── internal/tts (edge, openai)
    ├── internal/glyphs (pure-Go CBIN v1 loader)
    ├── internal/notify (bounded in-memory TTL clip store)
    ├── internal/devmedia (bounded in-memory TTL upload/preview store)
    ├── internal/ota (persistent activation v1/v2, firmware/assets catalog & streaming hosting)
    ├── internal/vision (HMAC tokens + OpenAI-compatible VLM client)
    └── internal/protocol
```

## OTA, раздача прошивок/ассетов и активация устройств

- `internal/ota.Manager` создаётся один раз на уровне `App` и передаётся во все вызовы `runtime.Build`/`runtime.Prepare` (`app.New`, `app.Reload`, `app.PatchSettings`) через `runtime.WithOTA`, поэтому `POST /admin/api/reload` и `PATCH /admin/api/settings` не теряют pending-коды, v2-ключи и каталог.
- Динамические параметры `ota.*` читаются через callback `func() config.OTAConfig`; `ota.storage_dir` попадает в `startup_snapshot` (`restart_required`), `ota.activation.hmac_master_key` маскируется и участвует в `computeRevision`.
- Активация v1/v2 (`code`, `hmac_auto`, `strict_v2`) сохраняет `activations.json` и `v2_keys.json` атомарно (`0600`). В `mode: "code"` `challenge` сохраняется между `202`-опросами ESP32 и сжигается при `activated`/TTL/ротации; ограниченный rate-limiter (≤ 4096 записей) возвращает `429` после 20 неудач/мин.
- При `ota.activation.enabled && enforce_transport` неактивированные устройства (вне нормализованного `server.auth.allowed_devices`) получают WS `403` и MQTT `CONNACK 5` (`mqttbroker.ErrNotAuthorized`).
- Загрузка `.bin` в Admin API идёт потоково через `io.Reader` + `multipart.NewReader` без буферизации 32 МиБ в RAM; раздача идёт через `os.OpenRoot` + `http.ServeContent` с явным `Content-Length`. Одноразовый `force: 1` использует `offered_at`, чтобы не зацикливать перепрошивку и поддерживать reflash той же версии.
- `protocol.features.mcp_20260728` из OTA хранится отдельно (`OTAHasMCP20260728`/`OTAMCP20260728`) и не затирает `Capabilities.MCP20260728` / `HelloUpdatedAt`; на MQTT `onConnect` передаёт `mcp.WithModernAllowed(false)` только при явном `false`.

## Push-команды и уведомления устройства

- `internal/app/device_control.go` маршрутизирует `notify`, `alert`, `system`, `custom` и `emotion` (`POST /admin/api/devices/{id}/...`): если аутентифицированный MQTT-клиент устройства подключён (`mqttbroker.Hooks.OnConnect`/`OnSubscribe`, неявная подписка на `devices/p2p/<mac_safe>` при `CONNECT` как в `xiaozhi-mqtt-gateway`, регистронезависимый `ClientsByMacSafe`, `mqttudp.PublishToDevice`), сообщение публикуется один раз по MQTT (работает и для idle MQTT без UDP-сессии, и для активной MQTT+UDP сессии без дублирования); иначе отправляется в активные WS-сессии через `sessionreg.SendToDevice` → `Session.SendControlJSON`.
- Поиск в `sessionreg`, `device.Registry` и `App.Devices()`/`DeviceDetail()` нормализует `:` и `_` без учёта регистра. Поле `online` остаётся `len(active_sessions) > 0`, а `mqtt_connected` передаётся отдельно.
- `notify` с `text` синтезируется через `deps.TTS`, упаковывается в mono Ogg Opus (`internal/audio/ogg.go`) и сохраняется в ограниченный in-memory TTL-кэш `internal/notify/store.go` (без фоновых горутин); раздача идёт по `GET|HEAD /xiaozhi/notify/<64 hex>.ogg`.
- `internal/glyphs` лениво загружает CBIN v1 шарды из `glyph_push.manifests` (symlink-safe через `os.OpenRoot`/`filepath.EvalSymlinks` и лимит 64 МиБ на шард) и прикрепляет `glyph_push` к `stt` и `tts.sentence_start` на WS и MQTT+UDP.

## MCP устройства, Vision и пользовательские инструменты

- `internal/mcp/device.go` реализует dual-version `DeviceClient` (`2026-07-28` и `2024-11-05`). Warmup отправляет `server/discover` с целочисленным id и `_meta`; legacy fallback допускается только по `-32601` или явному `supportedVersions` с `2024-11-05`, таймауты/`-32022`/битый JSON не переводят клиент на legacy. Каталог LLM всегда запрашивается с `withUserTools: false` и дополнительно фильтрует `annotations.audience: ["user"]`, обновляется лениво по `ttlMs` и перечитывает страницы с начала при `-32602` на курсоре. Отдельный `ListAllTools(withUserTools: true)` и `CallAdminTool` обслуживают админку и не расширяют model-facing кэш.
- На MQTT `mqttudp.Service` создаёт connection-level `DeviceClient` на `CONNECT` (idle-устройства без UDP-сессии тоже получают каталог) и публикует/принимает `type:"mcp"` через `devices/p2p/<mac_safe>`; при `hello` клиент заимствуется сессией (`ownsDeviceMCP: false`), получает `session_id`, а при завершении сессии сбрасывается условно (`ClearSessionID`, не затирая id новой сессии) и не закрывается. Завершение голосовой сессии отсоединяет только UDP-entry/MQTT-сессию, сохраняя долгоживущее MQTT-соединение и connection-level `DeviceClient` для админки и следующего `hello`; закрытие происходит при `onDisconnect`. WS-клиент создаётся в `handleHello`, регистрируется в `sessionreg.SetMCPClient` (очищается в `Remove`) и закрывается на cleanup. Устройства с MCP, но `mcp.enabled: false` или `mcp.device.enabled: false`, не попадают в каталог LLM/админку. `VisionProvider` и `cameraTimeout` MQTT-клиента читают актуальный snapshot из `runtime.Provider`, поэтому `vision.*` после reload применяется к уже подключённым idle-устройствам.
- Vision: `vision.TokenManager` создаётся один раз в `App` и передаётся в `runtime.Prepare` через `WithVisionTokens`, поэтому `POST /admin/api/reload` и `PATCH /admin/api/settings` не инвалидируют HMAC-токены активных сессий и in-flight загрузок. Для `2026-07-28` свежие `{url, token}` (TTL 60 с) передаются в `params._meta` каждого `tools/call` `self.camera.take_photo`; для legacy `initialize.params.capabilities.vision` получает TTL 2 ч, а при остатке < 1 ч сервер проактивно повторяет идемпотентный `initialize` при `hello`/новой сессии (включая заимствованный MQTT-клиент) и перед вызовом камеры. `internal/vision.Service` использует `netguard` (`Proxy: nil`, anti-SSRF, запрет cross-origin редиректов) и семафор `vision.max_concurrency`; `Vision.ValidRequestHost`/`BaseURL` валидируют `Host`, нормализуют IPv6 в скобках и логируют предупреждение при loopback/unspecified fallback. `POST /xiaozhi/vision/explain` проверяет `Device-Id`/HMAC, лимит тела, magic bytes JPEG/PNG/WebP и пишет в observability только метаданные стадии `vision` (`vision_explain` при успехе, `stage_error` при ошибке).
- `internal/devmedia.Store` живёт на уровне `App` (аналогично `notifyStore`), передаётся в `server.NewHTTP` и admin-backend, использует ленивую очистку без горутин и лимиты `60s / 16 слотов / 16 МиБ / 2 МиБ на файл`. `POST /xiaozhi/device-media/upload/<token>.jpg` заполняет одноразовый слот для `self.screen.snapshot`, `GET|HEAD /xiaozhi/device-media/preview/<token>.<ext>` отдаёт preview с явным `Content-Length`.
- `internal/app/device_mcp.go` обслуживает `/admin/api/devices/{id}/mcp/{tools,call,snapshot,preview}`: выбирает живой `DeviceClient` (MQTT приоритетно), применяет `confirm`/`allow_firmware_tools`, строгую проверку `url` для прошивочных/экранных инструментов, аудит `device_command` без аргументов/результатов и возвращает изображения/риск-бейджи. Веб-админка использует `apiFetch` с `FormData` для multipart-превью; в карточке устройства отображаются сохранённые `capabilities` (`mcp_20260728`, `mcp_protocol_version`, `vision_capable`), транспорт/протокол MCP, `vision_capable`, `allow_firmware_tools`, `user_only`/risk/`enabled` и раскрываемая `input_schema` каждого инструмента; секция `vision` в «Настройках сервера» показывает все `vision.*` с маскировкой секретов и provenance.

## Жизненный цикл сессии

- **WebSocket:** `internal/server/ws.go` принимает `/xiaozhi/v1/`, проверяет auth (HMAC-токен/whitelist) и `Protocol-Version` (1/2/3), создаёт `session.Session` + `wsOutput`. Read-loop разбирает `BinaryProtocol2/3` по согласованной версии и вызывает `sess.EnqueueJSON/EnqueueAudioPacket`; `session.Run(ctx)` крутит событийный цикл. `wsOutput.SendWire` оборачивает исходящие кадры в v2/v3; `SetWSVersion` вызывается из `handleHello` до ответного `hello`.
- **MQTT+UDP:** `internal/mqttudp` поднимает встроенный MQTT-брокер (`internal/mqttbroker`) и UDP-сокет. На `hello` (version 3, валидные `features`) создаёт `connectionId`/`key`/`nonce`, регистрирует `entry` в картах `entries` (по `connectionId`) и `byClient`, создаёт сессию с `udpOutput`, затем передаёт `hello` в сессию. UDP-датаграммы расшифровываются и попадают в `sess.EnqueueAudioPacket(plain, hdr.Timestamp)`; исходящее аудио шифруется с timestamp из сессии и уходит на зафиксированный адрес устройства.
- Оба транспорта сходятся в один и тот же `session.Session` и голосовой конвейер; различаются только `Output` (JSON/бинарные кадры) и wire-кодек (WS: `opus`/`pcm`; MQTT+UDP: только `opus`).

## Поток реплики

1. Аудио-кадры → decode (Opus) / raw PCM → при активном серверном AEC (realtime + `features.aec` + timestamp) `RefBuffer.LookupInto` + `aec.Processor.ProcessInPlace` (промах/разрыв → `ResetFarEnd`) → `processPCM` (пороги VAD и `preRoll` в сэмплах).
2. VAD (auto/realtime) или `listen stop` (manual) → `finishUtterance` → `startASR` (горутина, `asr_timeout`).
3. `evASRResult` → `handleUserText`:
   - если активна реплика и `barge_in=asr` и режим != `manual` → `abortCurrent()` затем `startTurn`;
   - иначе при активной реплике — игнор; иначе `startTurn`.
4. `startTurn`: `nextTurnID++`, `currentTurnID=turnID`, `turnCtx=WithCancel(connCtx)`, запись user-реплики в историю, `stt`, `tts start` (прошивка переходит в состояние speaking и только после этого принимает аудио-кадры), запуск `runTurn` (горутина).
5. `runTurn`:
   - горутина LLM: `llm.Stream(turnCtx, msgs, onDelta)` → `dialog.Splitter` → предложения в канал (буфер 16);
   - для каждого предложения: `dialog.CleanForTTS` при `chat.clean_tts_text` (по умолчанию `true`; удаление эмодзи, markdown, маркеров списков, `*ремарок*` и коротких описаний действий в скобках; пустые после очистки предложения пропускаются; при `false` текст идёт в TTS без изменений) → `tts.Synthesize` (таймаут) → ресемплинг в согласованный `audio.output_sample_rate` → нарезка/паддинг до `frame_samples` → Opus (`NewOpusEncoderWithConfig`: SILK WB 16 кГц или SWB CELT 24 кГц с RFC 6716 Code 0/2/3) или PCM → `tts sentence_start` → кадры в `outQueue` (буфер 32, backpressure) вместе с `frameDur` и `refPCM16k` для AEC;
   - при первом кадре — событие `evAudioStarted` (event loop выставляет `lastPlayingTurnID` и state=speaking);
   - после закрытия канала предложений — ожидание отправки/дропа всех кадров (`audioWG`), затем `evTurnFinished` (только если `turnID == currentTurnID`): `tts stop`, запись assistant-реплики в историю (очищенной через `CleanForTTS` при `chat.clean_tts_text`), `currentTurnID=0`.
6. `audioSender` (горутина на сессию): отправляет кадры с темпом `frameDur` (20/40/60 мс, первые 2 — бурст), перед отправкой проверяет `frame.turnID == currentTurnID`, иначе дропает и вызывает `done()`. Timestamp генерируется строго монотонным и ненулевым со снапом к сетке `lastTS + frameDurMS` при джиттере ≤20 мс; перед `SendWire` референс `refPCM16k` кладётся в `RefBuffer`.
7. `abortCurrent`: `turnCancel()`, `currentTurnID=0`, дренаж `outQueue` (с вызовом `done`), `tts stop`. `lastPlayingTurnID` не сбрасывается — см. правила abort в `docs/PROTOCOL.md` §3.

## Контексты и отмена

- `connCtx` — на соединение (отменяется при закрытии/таймауте/`goodbye`).
- `turnCtx` — на реплику, дочерний `connCtx`; отменяется при `abort`, barge-in, завершении, закрытии соединения.
- `llmCtx` — отдельный дочерний от `turnCtx` бюджет на фазу LLM/tool-цикла (`chat.llm_timeout`, fallback `60s`). При исчерпании `llmCtx` воркер шлёт `evTurnAbort` (`llm_budget_exceeded`), event loop вызывает `abortCurrent()`. При confirm-паузе остаток бюджета сохраняется, TTS вопроса и ожидание человека его не расходуют; после получения финального текста `llmCtx` освобождается до TTS/радио. Для инструментов с `ToolDef.TimeoutOverride > 0` (например `self.camera.take_photo`) вызов получает отдельный дочерний от `turnCtx` контекст, а потраченное время исключается из бюджета `llmCtx` (дедлайн продлевается на остаток + пауза), чтобы долгая загрузка фото + VLM не завершала реплику `llm_budget_exceeded`.
- `streamCtx` — дочерний от `turnCtx` контекст онлайн-радиопотока (`media.max_minutes`). Активность сессии поддерживается событием `evActivity` (интервал защищён от `chat.idle_timeout == 0` нижней границей `50ms`) и `s.touch()` в `handleTurnFinished`; на MQTT+UDP `e.sendAudio()` обновляет `e.lastActivity`.
- `media.Controller` — per-session координатор `TurnToken`/поколения и отложенного `PlaybackRequest` (`StartTurn`/`SetPending`/`TakePending`/`Cancel`/`Stop`/`Pause`/`Close`). Confirm-пауза передаёт запрос через `Pause`, согласие переносит его на новый токен в `startConfirmResume` (обязательный новый `tts start`, без `stt`/`Metrics.Turns`), отказ удаляет его и добавляет отменяющие `tool`-результаты для всех `remaining[current:]`.
- Фаза хода `turnPhase` (`phaseThinking`, `phaseTool`, `phaseConfirm`, `phaseRadio`) защищена `phaseMu` с проверкой `currentTurnID == turnID && turnID >= phaseTurnID`, чтобы `handleAbort()` в event loop безопасно применял окно `chat.abort_late_window` (`Q15=B`).
- Все результаты LLM/TTS проверяются по `turnID == currentTurnID` перед `tts stop`/записью в историю (`evAssistantReply` сохраняет ответ ассистента до старта радиопотока с проверкой `turnID` и `CleanForTTS`).
- `goleak` в тестах пакетов `session`, `mcp`, `media` проверяет отсутствие утечек горутин.

## Очереди и лимиты

| Что | Размер | Поведение при переполнении |
|---|---|---|
| `events` (JSON/аудио/внутренние события) | 256 | дроп + метрика `dropped_frames` |
| `outQueue` (исходящие аудио-кадры) | 32 | backpressure для TTS-горутины |
| LLM → TTS предложения | 16 | backpressure для LLM-стрима |
| JSON ≤ 64 КиБ; WS Opus-кадр ≤ 8 КиБ; WS PCM ≤ 32000 Б; UDP датаграмма ≤ 2048 Б, payload ≤ 1200 Б | — | дроп |

Память: event-loop владеет состоянием сессии без блокировок; общие данные (провайдеры, сторы) неизменяемы или защищены мьютексом; `pion/opus` энкодер создаётся на реплику (аллокации ~222 КБ/кадр — см. §8.6 плана), декодер — на сессию.

## Edge TTS: семафор и ретраи

- Экземпляр Edge-провайдера создаётся один на `Deps` и общий для всех сессий; внутри него — семафор на `tts.edge.max_concurrency` (по умолчанию 2) одновременных WebSocket-соединений к Edge.
- Слот берётся только на один вызов `Synthesize` (одно предложение), а не на реплику или сессию; после синтеза освобождается, поэтому длинные многопредложенческие ответы не монополизируют Edge.
- Ожидание слота использует `select` с `ctx.Done()`: при `abort`/barge-in или таймауте реплики ожидающий синтез сразу завершается, не занимая слот.
- При транзиентных ошибках (`websocket: bad handshake`, `no audio received`, skew/timeout, 429/5xx, reset/EOF) выполняются до `tts.edge.max_retries` повторов (по умолчанию 2) с экспоненциальной паузой `tts.edge.retry_backoff * 2^(attempt-1)` (база 500 мс). Постоянные ошибки (например, неверный голос/SSML) не повторяются.
- Бюджет времени на все попытки ограничен контекстом реплики (`chat.tts_timeout`, по умолчанию 30 с); при отмене контекста пауза между попытками прерывается.
- Нагрузка: при 5 одновременных ответах и лимите 2 задержка первого предложения для 3–5-го устройства ≈ 1–2 с; аудио уже синтезированных предложений продолжает проигрываться из `outQueue`, поэтому пауз в речи обычно нет.
- **Fallback:** при `tts.fallback_provider` (например, `openai`) создаётся цепочка `fallbackTTS{primary, fallback}`. Если основной провайдер вернул ошибку после своих ретраев (или пустое аудио) и контекст реплики ещё жив, то же предложение синтезируется запасным провайдером; при успехе используется его результат, при ошибке обоих — WARN-лог и пропуск предложения. Отмена контекста (`abort`/таймаут) fallback не запускает. Пустой текст провайдеров не вызывает.
- **Метрики:** время ожидания слота Edge пишется в этап `edge_tts_semaphore_wait` (count/avg_ms/max_ms, только для успешно полученных слотов), длительность вызова fallback — в `tts_fallback`. Обе метрики доступны в `GET /admin/api/status` (`stages`).

## Хранилище

OpenAI-клиент перед сериализацией запроса с непустым каталогом функций и
последней репликой `user` добавляет завершающую системную подсказку о вызове
инструментов для действий/актуальных данных и проверке результата перед заявлением
об успехе. Она подавляет копирование неподтверждённых ответов из старой истории,
но не заменяет решение модели о function calling. Добавление выполняется в новой
копии среза сообщений, не меняет историю вызывающего кода и не повторяется в
раундах после `tool`-результатов или при отключённых инструментах.

- `data/devices/<sanitized device>/history.jsonl` — сообщения `{role, content, ts}` (JSONL, append-only; чтение с игнором битых строк; окно `max_history_messages`/`max_history_chars`).
- `data/devices/registry.json` — реестр устройств (`device_id`, `last_seen`, `sessions`, `last_addr`, а также фактически переданные `board_model`/`firmware_version` из OTA, `audio_params`/`capabilities` из hello, `last_transport`, `last_revision`), атомарная запись (tmp+fsync+rename, права `0600`) и троттлинг обновлений активности.
- `data/admin/settings.yaml` — версионированный overlay изменений из веб-панели (`internal/settings`), хранящийся отдельно от базового YAML (поддерживает read-only монтирование `config.yaml` в Docker). Приоритет: defaults → базовый YAML → overlay → env (`XIAOZHI_*`) → `Validate`.
- `data/observability/` — ротируемые JSONL-сегменты событий (`events-YYYYMMDD-HH.jsonl`) и суточные атомарные JSON-агрегаты по часам UTC (`aggregates-YYYYMMDD.json`) с ограничением возраста/размера и памяти (`internal/observability`).
- Активные сессии — в памяти (`internal/sessionreg`), включают `config_revision` и доступны в админке.

## Конфигурация и reload

- `internal/settings.Load` → defaults → базовый YAML → overlay (`admin.settings_file`) → env-overrides (`XIAOZHI_*`) → `Validate`. Повреждённый существующий overlay не игнорируется молча (возвращается ошибка с инструкцией восстановления); `config.LoadBase` используется для `-healthcheck`.
- `internal/runtime` разделяет `Prepare` (строго локальная сборка провайдеров без запуска MCP stdio/HTTP) и `Activate`/`ActivateAsync` (подключение MCP только после записи и публикации новой ревизии). `Deps` включает `Vision *vision.Service`; `WithVisionTokens` и `WithHTTPAddr` передают общий HMAC-ключ и фактический HTTP-адрес (включая `:0`) из `App`.
- `runtime.Provider` хранит активный снапшот `Deps` (Cfg + Revision + ASR/LLM/TTS + MCP manager + Tools registry + Vision + сторы + метрики + Observability) с базовой ссылкой `refcount = 1`. Сессии (`ws.go`, `mqttudp.go`) и админские MCP-хендлеры вызывают `Acquire()`/`release()`.
- `App.Reload` (`POST /admin/api/reload`) и `App.PatchSettings` (`PATCH /admin/api/settings`) сериализованы через `cfgMu`. `expected_revision` сверяется с актуальным состоянием на диске, чтобы внешнее редактирование базового YAML возвращало `409 Conflict`. Временная недоступность MCP не отменяет сохранение: статус подключения отображается отдельно.
- `internal/netguard` обеспечивает единую политику HTTP(S) для диагностики и voice-инструментов: `Proxy: nil`, DNS-проверка в `DialContext`, запрет private/loopback по умолчанию (отдельные `allow_private_endpoints`/`allowed_private_hosts` для MCP и поиска, `media.allow_private_streams` только для радиопотоков), лимит редиректов и снятие чувствительных заголовков при cross-origin редиректе.
- MCP reconnect имеет одного retry-воркера на сервер. После публикации нового клиента воркер проверяет под `managedServer.mu`, что тот всё ещё `connected`, и под той же блокировкой освобождает `reconnecting`. Если HTTP-вызов или stdio watcher уже зарегистрировал повторный сбой, воркер продолжает попытки с backoff; сбой после освобождения флага запускает нового воркера. Завершившийся воркер не сбрасывает флаг своего преемника. Восстанавливаются соединение и каталог, но не повторяются неудачные `tools/call` с возможными внешними эффектами.
- `Cfg.Masked()` рекурсивно обходит вложенные карты и списки (`[]any`), маскируя `*secret*`, `*token*`, `api_key`, `signature_key`, `password` и **все** непустые строковые значения словарей `env`, `headers` и `extra_headers` → `***`. `vision.openai.api_key` участвует в `computeRevision`; `vision.*` и `mcp.device.allow_firmware_tools` присутствуют в provenance (`new_sessions`), но не входят в `startup_snapshot` и не редактируются через overlay.
- `netguard.ParseURL` запрещает userinfo в редактируемых endpoint URL при загрузке YAML/overlay, PATCH и проверке черновиков; ошибки валидации не содержат исходный URL. Для MCP credentials хранятся отдельно в секретных headers.

## Админка

- `GET /admin/` и `GET /admin/assets/*` — модульный веб-интерфейс (переключатель RU/EN, реестр локалей в `internal/admin/web/assets/i18n/`, вкладки «Обзор», «Настройки сервера», «Навыки и расширения», «Устройства», «Журнал», «Статистика»), встроенный через `//go:embed web` без внешних CDN и отдельного runtime. Чтобы добавить новый язык, достаточно создать `i18n/<code>.js` и зарегистрировать его через `registerLocale(...)` в `i18n/index.js`.
- При выключенной админке (`admin.enabled=false` или пустой `admin.token`) маршруты не регистрируются → 404.
- Токен вводится в UI, хранится в `sessionStorage`, передаётся только в `Authorization: Bearer` к `/admin/api/*`.
- Полный контракт API описан в [`docs/ADMIN_API.md`](ADMIN_API.md). Без токена — 401; >10 неудач с одного IP за минуту — 429; превышение тела — 413; конфликт ревизии — 409; лимит параллельных проверок `/settings/test` — 429.

## Метрики

`internal/metrics`: `uptime_sec`, `goroutines`, `rss_bytes` (`/proc/self/statm` на Linux, иначе `MemStats.Sys`), heap, `active_sessions`, `total_sessions`, `turns`, `dropped_frames`, `errors`, тайминги по этапам (`asr`, `tts`, `send_audio`, `edge_tts_semaphore_wait`, `tts_fallback` и т.п. — count/avg_ms/max_ms).

`internal/observability` синхронизирует чтение агрегатов и flush отдельной `aggregateMu`; запись телеметрии берёт только короткую `mu` и не ждёт дисковый I/O. Курсор журнала хранит индекс строки от начала сегмента, поэтому append не сдвигает следующие страницы. Ошибка TTS передаётся воркером через terminal event в event loop и сохраняется в `pendingConfirm` между сегментами одного логического обращения; успешное завершение LLM не превращает сбой TTS в `turns_ok`.

## Тестирование

- `internal/*` — юнит- и интеграционные тесты с моками (config, protocol, auth, audio golden fixtures libopus, asr, llm, tts, session с fakes, mqttbroker, mqttudp интеграционный, server OTA/WS auth/vision/devmedia, admin, devmedia, vision, mcp dual-version).
- `tests/e2e` — сквозной прогон через `app.App` (mock OpenAI-провайдеры): OTA → MQTT+UDP и WS, probe, админка, Vision pipeline, device media snapshot/preview и idle MQTT MCP warmup.
- `tests/load` — нагрузочный тест по методике Q9 (включается `XIAOZHI_LOAD_TEST=1`).
- `examples/simdevice` — ручной симулятор устройства (WS и MQTT+UDP).
