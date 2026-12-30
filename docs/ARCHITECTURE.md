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
    ├── internal/audio (pion/opus, PCM, resample)  ├── internal/asr (openai_http, funasr_ws)
    ├── internal/vad (energy)                      ├── internal/llm (OpenAI-compatible SSE)
    ├── internal/dialog (splitter, JSONL)          └── internal/tts (edge, openai)
    └── internal/protocol
```

## Жизненный цикл сессии

- **WebSocket:** `internal/server/ws.go` принимает `/xiaozhi/v1/`, проверяет auth (HMAC-токен/whitelist), создаёт `session.Session` + `wsOutput`. Read-loop запускает `sess.EnqueueJSON/EnqueueAudio`; `session.Run(ctx)` крутит событийный цикл.
- **MQTT+UDP:** `internal/mqttudp` поднимает встроенный MQTT-брокер (`internal/mqttbroker`) и UDP-сокет. На `hello` (version 3, валидные `features`) создаёт `connectionId`/`key`/`nonce`, регистрирует `entry` в картах `entries` (по `connectionId`) и `byClient`, создаёт сессию с `udpOutput`, затем передаёт `hello` в сессию. UDP-датаграммы расшифровываются и попадают в `sess.EnqueueAudio`; исходящее аудио шифруется и уходит на зафиксированный адрес устройства.
- Оба транспорта сходятся в один и тот же `session.Session` и голосовой конвейер; различаются только `Output` (JSON/бинарные кадры) и wire-кодек (WS: `opus`/`pcm`; MQTT+UDP: только `opus`).

## Поток реплики

1. Аудио-кадры → decode (Opus) / raw PCM → `processPCM`.
2. VAD (auto/realtime) или `listen stop` (manual) → `finishUtterance` → `startASR` (горутина, `asr_timeout`).
3. `evASRResult` → `handleUserText`:
   - если активна реплика и `barge_in=asr` и режим != `manual` → `abortCurrent()` затем `startTurn`;
   - иначе при активной реплике — игнор; иначе `startTurn`.
4. `startTurn`: `nextTurnID++`, `currentTurnID=turnID`, `turnCtx=WithCancel(connCtx)`, запись user-реплики в историю, `stt`, `tts start` (прошивка переходит в состояние speaking и только после этого принимает аудио-кадры), запуск `runTurn` (горутина).
5. `runTurn`:
   - горутина LLM: `llm.Stream(turnCtx, msgs, onDelta)` → `dialog.Splitter` → предложения в канал (буфер 16);
   - для каждого предложения: `dialog.CleanForTTS` при `chat.clean_tts_text` (по умолчанию `true`; удаление эмодзи, markdown, маркеров списков, `*ремарок*` и коротких описаний действий в скобках; пустые после очистки предложения пропускаются; при `false` текст идёт в TTS без изменений) → `tts.Synthesize` (таймаут) → ресемплинг в 16 кГц → нарезка/паддинг до 960 сэмплов → Opus (`EncodeSILK` WB) или PCM (1920 Б) → `tts sentence_start` (текст после очистки) → кадры в `outQueue` (буфер 32, backpressure);
   - при первом кадре — событие `evAudioStarted` (event loop выставляет `lastPlayingTurnID` и state=speaking);
   - после закрытия канала предложений — ожидание отправки/дропа всех кадров (`audioWG`), затем `evTurnFinished` (только если `turnID == currentTurnID`): `tts stop`, запись assistant-реплики в историю (очищенной через `CleanForTTS` при `chat.clean_tts_text`), `currentTurnID=0`.
6. `audioSender` (горутина на сессию): отправляет кадры с темпом 60 мс (первые 2 — бурст), перед отправкой проверяет `frame.turnID == currentTurnID`, иначе дропает и вызывает `done()`.
7. `abortCurrent`: `turnCancel()`, `currentTurnID=0`, дренаж `outQueue` (с вызовом `done`), `tts stop`. `lastPlayingTurnID` не сбрасывается — см. правила abort в `docs/PROTOCOL.md` §3.

## Контексты и отмена

- `connCtx` — на соединение (отменяется при закрытии/таймауте/`goodbye`).
- `turnCtx` — на реплику, дочерний `connCtx`; отменяется при `abort`, barge-in, завершении, закрытии соединения.
- Все результаты LLM/TTS проверяются по `turnID == currentTurnID` перед `tts stop`/записью в историю; запоздалые дельты/результаты отбрасываются.
- `goleak` в тестах пакета `session` проверяет отсутствие утечек горутин.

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

- `data/devices/<sanitized device>/history.jsonl` — сообщения `{role, content, ts}` (JSONL, append-only; чтение с игнором битых строк; окно `max_history_messages`/`max_history_chars`).
- `data/devices/registry.json` — реестр устройств (`device_id`, `last_seen`, `sessions`, `last_addr`), атомарная запись через tmp+rename.
- Активные сессии — в памяти (`internal/sessionreg`), доступны в админке.

## Конфигурация и reload

- `internal/config.Load` → дефолты → YAML → env-overrides (`XIAOZHI_*`) → `Validate`.
- `runtime.Provider` хранит `atomic.Pointer[Deps]` (Cfg + ASR/LLM/TTS + сторы + метрики). Новые сессии берут актуальный снапшот; активные продолжают со своим.
- `App.Reload` (админка `POST /admin/api/reload`): перечитывает файл, валидирует, собирает новые провайдеры, атомарно подменяет снапшот, обновляет `log.level`. Изменения портов/транспортов/секретов требуют рестарта.
- `Cfg.Masked()` маскирует `*secret*`, `*token*`, `api_key`, `signature_key`, `password` → `***`.

## Админка

- `GET /admin/` — публичная статическая HTML-оболочка (`embed`), без данных и секретов; при выключенной админке (`admin.enabled=false` или пустой `admin.token`) маршрут не регистрируется → 404.
- Токен вводится в UI, хранится в `sessionStorage`, передаётся только в `Authorization: Bearer` к `/admin/api/*`.
- API: `status`, `devices`, `sessions`, `config`, `providers/test` (POST), `reload` (POST). Без токена — 401; >10 неудач с одного IP за минуту — 429.

## Метрики

`internal/metrics`: `uptime_sec`, `goroutines`, `rss_bytes` (`/proc/self/statm` на Linux, иначе `MemStats.Sys`), heap, `active_sessions`, `total_sessions`, `turns`, `dropped_frames`, `errors`, тайминги по этапам (`asr`, `tts`, `send_audio`, `edge_tts_semaphore_wait`, `tts_fallback` и т.п. — count/avg_ms/max_ms).

## Тестирование

- `internal/*` — юнит- и интеграционные тесты с моками (config, protocol, auth, audio golden fixtures libopus, asr, llm, tts, session с fakes, mqttbroker, mqttudp интеграционный, server OTA/WS auth/e2e, admin).
- `tests/e2e` — сквозной прогон через `app.App` (mock OpenAI-провайдеры): OTA → MQTT+UDP и WS, probe, админка.
- `tests/load` — нагрузочный тест по методике Q9 (включается `XIAOZHI_LOAD_TEST=1`).
- `examples/simdevice` — ручной симулятор устройства (WS и MQTT+UDP).
