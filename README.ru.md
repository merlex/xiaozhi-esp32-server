# xiaozhi-go

[English](README.md) | **Русский**

Лёгкий Go-бэкенд для ESP32-устройств **xiaozhi-esp32**: OTA, WebSocket, встроенный MQTT+UDP-шлюз, голосовой конвейер VAD → ASR → LLM → TTS → Opus/PCM, встроенная админка и конфигурация в YAML.

Проект — чистая перепись (clean-room, без CGO) серверной части [xinnan-tech/xiaozhi-esp32-server](https://github.com/xinnan-tech/xiaozhi-esp32-server) с целью снизить потребление памяти и упростить запуск на Raspberry Pi / мини-ПК (1–5 устройств). Протокол совместим с прошивкой xiaozhi-esp32 (OTA + WebSocket `/xiaozhi/v1/` + MQTT+UDP по протоколу `xiaozhi-mqtt-gateway`).

## Возможности (MVP)

- **Транспорты:** WebSocket `/xiaozhi/v1/` (форматы `opus` и `pcm`, бинарный протокол v1/v2/v3 по `Protocol-Version`/`hello.version`, сервер отдаёт `websocket.version` в OTA) и встроенный MQTT+UDP-шлюз в том же процессе (AES-128-CTR, `nonce`/`connectionId`, sequence-фильтр, UDP probe v2).
- **OTA:** `POST /xiaozhi/ota/` — выдаёт `websocket{url,token,version}` (версия из `server.ws_protocol_version`: 1, 2 или 3) или `mqtt{...}` параметры, разбирает `Accept-Language`, `partition_table`, `protocol.features`, `User-Agent` и `minimum_free_heap_size` (строка или число). Опциональная активация устройств v1 (6-значный код) / v2 (eFuse `HMAC-SHA256`, `POST /xiaozhi/ota/activate`, режимы `code` | `hmac_auto` | `strict_v2`, env `XIAOZHI_OTA_HMAC_MASTER_KEY`, блокировка WS `403` / MQTT `CONNACK 5`) и потоковая раздача прошивок/ассетов (`/xiaozhi/ota/firmware/<32 hex>.bin`, `/xiaozhi/ota/assets/<32 hex>.bin`, одноразовый `force: 1`, `self.assets.set_download_url`) управляются через вкладку «OTA и активация» и `/admin/api/ota/*`. Авторизация WebSocket — upstream HMAC-токен (`<base64url(HMAC-SHA256)>.<ts>`), при непустом `mqttudp.signature_key` MQTT-пароль — `Base64(HMAC-SHA256(key, client_id|username))`. Независимые переключатели WS/MQTT auth.
- **Голосовой конвейер:** энергетический VAD (pure Go, пороги в сэмплах для любой длительности кадра), сегментация речи, ASR, стриминговый LLM (OpenAI-compatible SSE), TTS по предложениям, настраиваемый выход `audio.output_sample_rate` (16000/24000) и `audio.frame_duration_ms` (20/40/60): Opus SILK WB 16 кГц или SWB CELT 24 кГц (`pion/opus`, pure Go, RFC 6716 Code 0/2/3), или сырой PCM. Без CGO, ffmpeg и Python.
- **MCP и инструменты ассистента (включаются `mcp.enabled: true`):** стриминговый OpenAI-compatible function calling (`delta.tool_calls`), клиенты MCP stdio и Streamable HTTP/SSE, MCP устройства xiaozhi по WS и MQTT+UDP (современная ревизия `2026-07-28`: `server/discover`, `_meta`, `ttlMs`, безопасный fallback по `-32601` на legacy `2024-11-05`, `withUserTools: false` для каталога LLM, connection-level warmup на MQTT для idle-устройств), камера/Vision (`vision.*`, `POST /xiaozhi/vision/explain` с OpenAI-совместимой VLM или внешним Vision-сервисом через `provider: external`), встроенные инструменты `weather` (Open-Meteo), `news` (RSS/Atom), опциональный `search` (Tavily через `XIAOZHI_TOOLS_SEARCH_API_KEY` или Yandex Cloud Search API v2 через `XIAOZHI_TOOLS_SEARCH_API_KEY` + `tools.search.folder_id` / `XIAOZHI_TOOLS_SEARCH_FOLDER_ID`) и онлайн-радио (`play_radio`/`stop_media` через RadioBrowser). Безопасность: allowlist (точное имя или префикс с `*`), голосовое подтверждение `confirm` со строгим совпадением всей фразы, маскирование `mcp.servers[].env/headers` и `vision.openai.extra_headers`, запрет логирования аргументов/результатов/фото/токенов, SSRF-проверка в `DialContext` (`Proxy: nil`).
- **Онлайн-радио (`media.enabled: true`):** серверный поток MP3 → согласованные выходные частота/длительность кадра → существующий `outQueue`/`audioSender` (Opus SILK/CELT или WS PCM) в открытом аудиоканале (одинаково работает на WS и MQTT+UDP, без `notify` и HTTP Ogg endpoint).
- **Прерывание:** явный `abort` от устройства и **ASR-barge-in** (`chat.barge_in: asr`), плюс опциональный ранний VAD-barge-in (`chat.barge_in: vad`) в `listen.mode: "realtime"` для full-duplex устройств с device-AEC или pure-Go серверным AEC (`audio.aec.enabled: true`, синхронизация по timestamp через WS v2 и MQTT+UDP). Отключается `chat.barge_in: none`, не работает в `manual`. Гибридный контракт late-abort (`chat.abort_late_window`, по умолчанию `500ms`): поздний `abort` игнорируется только внутри окна после barge-in в `phaseThinking`; вне окна и в фазах tool/confirm/радио отменяет немедленно; в простое очищает pending confirm без `tts stop`.
- **Hi ESP во время радио (WHA103):** прошивка с `CONFIG_WAKE_WORD_DETECTION_IN_SPEAKING=y` локально распознаёт Hi ESP, отправляет `abort`, очищает буфер воспроизведения и включает обычное прослушивание. Произнесите команду после popup; `chat.barge_in: none` можно сохранить. Это отдельная настройка прошивки, а не постоянный ASR поверх радио/AEC; акустическая проверка на плате обязательна. На проверке WHA103 при громкости 70 воспроизведение насыщало микрофон (`peak=32768`), и Hi ESP во время радио надёжно не срабатывал; надёжный fallback — кнопка (её `abort` останавливает поток, после чего следующая голосовая команда распознаётся).
- **Провайдеры:** LLM — любой OpenAI-совместимый (`/chat/completions`, streaming: DeepSeek, Ollama, OpenRouter, OpenAI и т.д.); ASR — OpenAI-compatible HTTP (`/audio/transcriptions`) и FunASR Server по WebSocket-протоколу upstream; TTS — EdgeTTS (бесплатно, онлайн), OpenAI-compatible (`/audio/speech`, `response_format: pcm`).
- **Память диалога:** JSONL на устройство (`data/devices/<device>/history.jsonl`), окно по числу сообщений/символов, реестр устройств.
- **Сообщения устройства, уведомления и UI:** асинхронные голосовые уведомления (`type: "notify"` с внешним `audio_url` или встроенным синтезом `text` → TTS → pure-Go Ogg Opus с раздачей `/xiaozhi/notify/<64 hex>.ogg`), эмоции `llm` (21 каноническая эмоция `noto_emoji.h`, включается `chat.emotions.enabled`), `alert`, `system` (`reboot`), `custom` (JSON-объект), динамическая подгрузка глифов LVGL CBIN v1 (`glyph_push.*`, `features.glyph_push`, `hello.text_font`), `abort.reason: "wake_word_detected"` и настраиваемый `chat.wake_word.mode` (`llm` | `reply` | `ignore`). Доставка push-команд работает для idle MQTT-подписчиков и активных WS-сессий без дублирования через `/admin/api/devices/{id}/{notify,alert,system,custom,emotion}` и кнопки действий в модалке устройства. В модалке устройства также доступно администрирование user-only MCP-инструментов (`/admin/api/devices/{id}/mcp/{tools,call,snapshot,preview}`): список с бейджами `user-only`/риска, подтверждаемый `self.reboot`, `self.upgrade_firmware`/`self.assets.set_download_url` (флаг базового YAML `mcp.device.allow_firmware_tools`, по умолчанию `false`), информация/скриншот/превью экрана через временные devmedia URL и универсальный JSON-вызов кастомных инструментов платы.
- **Встроенная админка:** `/admin/` (HTML + JSON API под Bearer-токеном) — статус/RSS/goroutines/метрики этапов, сессии, устройства (включая `mqtt_connected`, `glyph_push`, `text_font` и push-действия), конфиг с маскированием секретов, тест провайдеров, hot-reload части настроек.
- **Наблюдаемость:** структурные логи `slog`, тайминги этапов, счётчики ошибок/дропов.

Вне MVP (этап 2, см. план): локальные модели ASR/TTS/vision (встроенный Vision использует OpenAI-совместимый мультимодальный endpoint), RAG, voiceprint, клонирование голоса, звонки между устройствами, CELT 48 кГц/20 мс, локальная/онлайн-музыка, внешний MCP endpoint, Java/Vue-менеджер. Серверный AEC реализован на pure Go и включается опционально; акустическая настройка, декодирование Opus Code 2/3, воспроизведение сгенерированного Ogg Opus `notify`, эмоции и full-bundle CBIN `glyph_push` требуют проверки на реальном железе ESP32.

## Быстрый старт

Требуется Go 1.26+ (или готовый бинарь/контейнер). Go-модуль: `github.com/merlex/xiaozhi-esp32-server`.

```bash
cp configs/config.example.yaml configs/config.yaml
# впишите ключи/URL провайдеров (или используйте env XIAOZHI_*_API_KEY)
go run ./cmd/xiaozhi-go -config configs/config.yaml
```

Или через `Makefile` (полный список команд — `make help`):

```bash
make run          # создаст configs/config.yaml из примера при отсутствии и запустит сервер
make build        # сборка бинаря в dist/xiaozhi-go (CGO_ENABLED=0)
make check        # fmt-check, vet, lint, test (-race), build
```

Сервер поднимет:
- HTTP `0.0.0.0:8003` — OTA `/xiaozhi/ota/`, `/healthz`, админка `/admin/`;
- WebSocket `0.0.0.0:8000` — `/xiaozhi/v1/`;
- MQTT `0.0.0.0:1883` и UDP `0.0.0.0:8884` — если `mqttudp.enabled: true`.

В прошивке устройства укажите OTA-адрес `http://<ip-сервера>:8003/xiaozhi/ota/` — устройство само получит `websocket.url` или `mqtt`-параметры.

Проверка без железа — симулятор устройства (генерирует тон или читает WAV):

```bash
go run ./examples/simdevice -ota http://127.0.0.1:8003/xiaozhi/ota/ -device-id aa:bb:cc:dd:ee:ff -transport auto
go run ./examples/simdevice -ota http://127.0.0.1:8003/xiaozhi/ota/ -text "привет" -transport ws
# Доп. флаги: -abort-reason wake_word_detected, -glyph-push, -text-font-bundle noto-v1
```

### Пример конфигурации (только API, без локальных моделей)

```yaml
llm:
  provider: openai
  openai:
    base_url: "https://api.deepseek.com/v1"   # или http://127.0.0.1:11434/v1 (Ollama)
    api_key: "..."
    model: "deepseek-chat"
asr:
  provider: openai_http                        # или funasr_ws
  openai_http:
    base_url: "https://api.openai.com/v1"
    api_key: "..."
    model: "whisper-1"
tts:
  provider: edge                               # бесплатно, онлайн; или openai
  fallback_provider: ""                        # опционально: "openai" — запасной TTS при сбое Edge
  edge:
    voice: "ru-RU-SvetlanaNeural"
    max_concurrency: 2                         # максимум одновременных Edge TTS WebSocket-соединений (на процесс)
    max_retries: 2                             # повторов на предложение при временных сбоях Edge
    retry_backoff: "500ms"                     # начальная пауза перед повтором (удваивается)
```

EdgeTTS — бесплатный онлайн-провайдер. Так как сервис общий и ограничивает частоту запросов, сервер ограничивает число одновременных Edge TTS WebSocket-соединений на процесс (`tts.edge.max_concurrency`, по умолчанию `2`) и повторяет временные сбои (`websocket: bad handshake`, `no audio received`, таймауты, 429/5xx) до `tts.edge.max_retries` раз (по умолчанию `2`) с экспоненциальной паузой от `tts.edge.retry_backoff` (по умолчанию `500ms`). Слот семафора занимается только на синтез одного предложения, а ожидание уважает контекст реплики — прерванный ответ сразу перестаёт ждать. При 1–5 устройствах одновременные ответы встают в очередь максимум на ~1–2 с.

Если задать `tts.fallback_provider: openai` (и настроить секцию `tts.openai`), то после исчерпания ретраев Edge то же предложение синтезируется OpenAI-совместимым TTS (`/audio/speech`); если не получится и он — предложение пропускается с предупреждением. Время ожидания слота и вызовы fallback видны в `/admin/api/status` как метрики этапов `edge_tts_semaphore_wait` и `tts_fallback`.

Перед синтезом каждое предложение очищается `dialog.CleanForTTS`: удаляются эмодзи, markdown-разметка, маркеры списков, ремарки в `*звёздочках*` и короткие описания действий/эмоций в скобках вроде `(улыбается)` / `(smiles)`; предложения без произносимого текста пропускаются. Очищенный текст идёт в `tts sentence_start` и сохраняется как ответ ассистента в истории диалога, чтобы модель не копировала эмодзи/markdown. Очистка включена по умолчанию и отключается `chat.clean_tts_text: false` (тогда текст модели уходит в TTS и историю без изменений). В `chat.system_prompt` явно просите обычный текст для озвучивания (см. `configs/config.example.yaml`).

Полный список параметров с комментариями — в [`configs/config.example.yaml`](configs/config.example.yaml).

Если доступны функции и последним сообщением пришёл запрос пользователя,
OpenAI-клиент добавляет локальную для запроса подсказку: выполнять действия
через вызовы инструментов и подтверждать успех их результатами. Подсказка не
сохраняется в истории и не добавляется после результатов инструментов. Это
снижает копирование прежних неподтверждённых заявлений о выполнении действий;
выбор инструмента по-прежнему зависит от модели и не гарантируется подсказкой.

### MQTT+UDP

```yaml
mqttudp:
  enabled: true
  mqtt_listen: "0.0.0.0:1883"
  mqtt_external_host: "192.168.1.50"   # адрес, который увидят устройства
  mqtt_external_port: 1883
  udp_listen: "0.0.0.0:8884"
  udp_external_host: "192.168.1.50"
  udp_external_port: 8884
  signature_key: "change-me-long-random"  # включает проверку MQTT-пароля
  udp_probe:
    enabled: true
```

При включённом `mqttudp` OTA выдаёт `mqtt`-блок (endpoint, client_id, username, password, publish_topic=`device-server`, subscribe_topic=`devices/p2p/<mac>`), а WebSocket остаётся доступен по прямому адресу.

### Админка

Включите `admin.enabled: true` и задайте `admin.token` (или env `XIAOZHI_ADMIN_TOKEN`). Откройте `http://<сервер>:8003/admin/`, введите токен — он хранится в `sessionStorage` и передаётся только в `Authorization: Bearer` к `/admin/api/*`.

Встроенный интерфейс с вкладками (переключатель русского/английского языка с сохранением в `localStorage`, расширяемый через `internal/admin/web/assets/i18n/`, без внешних CDN, один pure-Go бинарь):
- **Обзор** — аптайм, RSS/heap/горутины (с запуска), устройства онлайн, активные сессии, тест провайдеров, reload.
- **Настройки сервера** — структурированный просмотр всех секций (включая `vision.*`) с маскированием секретов и headers/extra_headers, источником значения (`default`/`yaml`/`overlay`/`env`) и признаком применимости (новые сессии / сразу глобально / нужен рестарт).
- **Навыки и расширения** — единый список и кнопка **«Добавить элемент»** для RSS/Atom-лент новостей, локального каталога MP3-радиостанций (`media.stations` + управляемый fallback RadioBrowser), погоды Open-Meteo, поиска Tavily/Yandex и внешних HTTP MCP-подключений (`stdio`-серверы только для просмотра, меняются в базовом YAML). Поддерживаются проверка несохранённого черновика без сохранения и возврата секретов (`POST /admin/api/settings/test`), операции над секретами `keep/set/delete` и обработка конфликта ревизии (`409`): панель перечитывает актуальные настройки и применяет правки черновика через ключевые операции (`feed_ops`/`station_ops`, точечные патчи MCP) без перезаписи чужих изменений.
- **Устройства** — известные, онлайн и idle MQTT-устройства (счётчики `MQTT: N` на «Обзоре» и «Устройствах»), фактически переданные модель/прошивка из OTA (без подстановки дефолтов), параметры аудио и возможности из `hello` (включая `glyph_push`, `mcp_20260728`, `mcp_protocol_version`, `vision_capable` и `text_font`), встроенные формы команд (`notify` text/`audio_url`/`force`, `alert`, `emotion`, `custom`, `reboot`) с выводом результата прямо внутри модалки, панель MCP-инструментов (бейджи транспорта/протокола/Vision, `allow_firmware_tools`, `user-only`/риска/`enabled`, раскрываемая схема аргументов) со скриншотом/превью, защитой прошивочных инструментов (`mcp.device.allow_firmware_tools`) и универсальным JSON-вызовом, активные сессии с `config_revision` и кнопки принудительного переподключения (`POST /admin/api/sessions/disconnect`, `POST /admin/api/sessions/{id}/disconnect`), чтобы устройства сразу подхватили новые настройки.
- **Журнал** и **Статистика** — ограниченные диагностические события (без аудио, текстов диалогов, аргументов инструментов и секретов) и почасовые UTC-агрегаты с явными границами `requested`/`effective`, ротацией (`7 дней` / `100 MiB`, настраивается в `observability.*`) и индикацией полноты/потерь.

Изменения из панели сохраняются атомарно в `admin.settings_file` (по умолчанию `data/admin/settings.yaml`, права `0600`) без перезаписи базового YAML (работает с `:ro` монтированием в Docker). Приоритет: `defaults → базовый YAML → overlay → env XIAOZHI_* → Validate`. Изменения применяются к **новым сессиям**; активные сессии удерживают старый снапшот через `runtime.Provider.Acquire()`. Резервное копирование выполняется копированием `data/admin/settings.yaml`; при повреждении файла сервер сообщает ошибку с инструкцией восстановления (вернуть из backup или удалить битый файл и перечитать), а `-healthcheck` читает только базовый YAML.

Полный контракт API: [`docs/ADMIN_API.md`](docs/ADMIN_API.md).

В редактируемых URL запрещены встроенные логин/пароль, включая базовый YAML и overlay; авторизацию MCP перенесите в секретный `headers.Authorization`. Пагинация журнала остаётся стабильной при добавлении событий, а статистика читает согласованный снимок во время записи на диск. Ошибки/таймауты TTS учитываются в исходе обращения даже после успешного синтеза следующих предложений или возобновления после подтверждения.

## Деплой на Raspberry Pi

Сборка без CGO (arm64 / armv7) — напрямую или через `make build-arm64` / `make build-armv7`:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/xiaozhi-go-linux-arm64 ./cmd/xiaozhi-go
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o dist/xiaozhi-go-linux-armv7 ./cmd/xiaozhi-go
```

Установка (пример):

```bash
sudo useradd -r -s /usr/sbin/nologin xiaozhi
sudo mkdir -p /opt/xiaozhi-go/configs /opt/xiaozhi-go/data
sudo cp dist/xiaozhi-go-linux-arm64 /opt/xiaozhi-go/xiaozhi-go
sudo cp configs/config.example.yaml /opt/xiaozhi-go/configs/config.yaml   # отредактируйте
sudo cp deploy/xiaozhi-go.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now xiaozhi-go
```

Docker Compose (рекомендуется — запускает `xiaozhi-go` вместе с локальным OpenAI-совместимым Whisper-сервером):

```bash
cp configs/config.example.yaml configs/config.yaml
cp .env.example .env   # опционально: порты, модель Whisper и секреты XIAOZHI_*
make docker-up         # или: docker compose up -d --build
make docker-logs       # логи контейнеров
make docker-ps         # статус и healthcheck
make docker-down       # остановка
```

По умолчанию Compose поднимает `whisper` (`ghcr.io/speaches-ai/speaches:latest-cpu`) на `127.0.0.1:8001` (`http://whisper:8000/v1` внутри сети Compose) с сохранением весов модели в volume `whisper-cache` и автоматически перенаправляет ASR в `xiaozhi-go` на него. Модель меняется через `XIAOZHI_WHISPER_MODEL` (по умолчанию `Systran/faster-whisper-small`), язык можно зафиксировать через `XIAOZHI_ASR_LANGUAGE` (например, `ru`). Чтобы использовать внешний ASR из `configs/config.yaml`, задайте пустые `XIAOZHI_ASR_BASE_URL=` и `XIAOZHI_ASR_MODEL=` в `.env`.

Docker напрямую:

```bash
make docker-build      # или: docker build -t xiaozhi-go:latest .
docker run -d --name xiaozhi-go -p 8003:8003 -p 8000:8000 -p 1883:1883 -p 8884:8884/udp \
  -v $PWD/configs/config.yaml:/app/configs/config.yaml:ro -v xiaozhi-data:/app/data xiaozhi-go:latest
```

В образе встроен `HEALTHCHECK` через флаг `-healthcheck` (проверяет `/healthz` без curl/wget).

## Тесты и замеры

```bash
make test         # go test -race ./...
make lint         # golangci-lint run ./...
make check        # fmt-check + vet + lint + test + build
make bench        # бенчмарки
make test-load    # нагрузочный тест (Q9-методика, WS + MQTT+UDP, ~60 с)
```

Или напрямую:

```bash
go build ./...
go vet ./...
go test ./... -race
go test ./... -bench=. -benchmem
XIAOZHI_LOAD_TEST=1 go test ./tests/load/ -run TestLoad -v -timeout 300s   # ~60 c, WS + MQTT+UDP
```

Итоги локальных замеров на Apple M2 Max (macOS arm64, mock-провайдеры) — в [docs/benchmarks.md](docs/benchmarks.md): idle RSS ≈ 13 МБ, 5 одновременных сессий ≈ 29–33 МБ, 0 ошибок на 150 реплик, p95 полного хода ≈ 122–127 мс (из них ~60 мс — обязательный темп 2 Opus-кадров по 60 мс). Нагрузочный тест также сравнивает **WebSocket и MQTT+UDP** бок о бок (общий конвейер, одни mock-провайдеры, отдельный процесс на транспорт): на loopback задержка и память у обоих транспортов практически одинаковы, так как ход определяется общим конвейером и темпом отправки аудио. Baseline upstream в Docker на этой машине ещё не снят (см. раздел «Статус» в benchmarks).

### CI/CD (GitHub Actions)

- [`.github/workflows/ci.yml`](.github/workflows/ci.yml) — запускается на push в `main`, pull request и вручную: проверяет `gofmt`, `go vet`, `golangci-lint` v2, прогоняет `go test -race` с atomic-покрытием (публикует Job Summary, артефакты `coverage.out`/`coverage.html` и обновляемый комментарий в PR для не-fork веток), а также проверяет pure-Go сборку (`linux/amd64`, `linux/arm64`, `linux/armv7`) и multi-arch Docker Buildx сборку без публикации.
- [`.github/workflows/release.yml`](.github/workflows/release.yml) — запускается по тегам `v*` и вручную (`workflow_dispatch`): проверяет форматирование, линтеры и тесты, затем публикует архивы `linux/amd64`, `linux/arm64`, `linux/armv7` с `checksums.txt` в GitHub Releases и пушит multi-arch Docker-образ (`linux/amd64`, `linux/arm64`, `linux/arm/v7`) в `ghcr.io/merlex/xiaozhi-esp32-server`. При ручном запуске бинарники загружаются как артефакт, а Docker-образ пушится только при включённом `push_image`.

## Документация

- [`docs/PROTOCOL.md`](docs/PROTOCOL.md) — OTA, WebSocket, MQTT+UDP, авторизация, состояния реплик/abort, форматы аудио.
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — компоненты, потоки данных, контексты/поколения реплик, память, reload.
- [`docs/benchmarks.md`](docs/benchmarks.md) — методика Q9 и результаты.
- [`docs/tasks/go-xiaozhi-core/`](docs/tasks/go-xiaozhi-core/) — ТЗ, вопросы/ответы, план, отчёты ревью и журнал выполнения.

## Структура репозитория

```
cmd/xiaozhi-go/          точка входа
internal/config/         YAML-конфиг, валидация, маскирование, reload
internal/logging/        slog
internal/protocol/       JSON-сообщения, UDP-заголовок, probe v2, OTA
internal/auth/           WS HMAC-токен, MQTT-подпись пароля
internal/audio/          pion/opus codec, PCM/ресемплинг/mp3/wav
internal/vad/            energy VAD
internal/asr/            openai_http, funasr_ws
internal/llm/            OpenAI-compatible SSE
internal/tts/            edge-tts-go, OpenAI-compatible TTS
internal/dialog/         splitter, JSONL-история
internal/device/         реестр устройств
internal/session/        машина состояний сессии и голосовой конвейер
internal/server/         HTTP (OTA/healthz) и WebSocket
internal/mqttbroker/     минимальный встроенный MQTT-брокер (auth, ACL)
internal/mqttclient/     минимальный MQTT-клиент (тесты, симулятор)
internal/mqttudp/        UDP-транспорт (AES-128-CTR, sequence, probe)
internal/admin/          встроенная админка (HTML + JSON API)
internal/app/            сборка приложения, reload, Backend админки
examples/simdevice/      симулятор устройства (WS и MQTT+UDP)
tests/e2e/               сквозные тесты через приложение
tests/load/              нагрузочный тест/замеры (Q9)
```

## Ограничения и безопасность

- Проект не проходил оценку безопасности; для публичного развёртывания используйте токены (`server.auth`, `admin.token`, `mqttudp.signature_key`) и firewall/VPN. Админка без токена выключена (404).
- Аудио в MQTT+UDP шифруется AES-128-CTR без аутентификации (как в upstream gateway); probe v2 использует HMAC-SHA256.
- Серверный AEC (`audio.aec.enabled: true`) написан на pure Go (CGO_ENABLED=0) и включается опционально. Требует `listen.mode: "realtime"`, `features.aec: true` и транспорт с timestamp (WS v2 или MQTT+UDP); на WS v1/v3 пишется предупреждение и аудио идёт passthrough. Акустическую настройку и воспроизведение RFC 6716 Code 2/3 нужно проверять на физическом ESP32.
- Внешние API (ASR/LLM/TTS) — на вашей ответственности; ключи не логируются и маскируются в админке.
- EdgeTTS-провайдер реализован через `github.com/difyz9/edge-tts-go`; автотесты покрывают его ретраи и семафор с фейковым потоком, а сам живой сервис Edge требует сети.

## Лицензия и благодарности

MIT (см. [`LICENSE`](LICENSE)). Протоколы и формат конфигурации основаны на MIT-проектах [xinnan-tech/xiaozhi-esp32-server](https://github.com/xinnan-tech/xiaozhi-esp32-server) и [xinnan-tech/xiaozhi-mqtt-gateway](https://github.com/xinnan-tech/xiaozhi-mqtt-gateway) (совместимость с прошивкой [78/xiaozhi-esp32](https://github.com/78/xiaozhi-esp32)); исходный код upstream не копировался.
