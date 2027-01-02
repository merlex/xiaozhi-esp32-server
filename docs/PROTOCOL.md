# Протокол xiaozhi-go

Совместимость: прошивка xiaozhi-esp32 (OTA + WebSocket `/xiaozhi/v1/` + MQTT+UDP по протоколу `xiaozhi-mqtt-gateway`). Источники: `.reference/xiaozhi-esp32-server`, `.reference/xiaozhi-mqtt-gateway` (см. план `docs/tasks/go-xiaozhi-core/plan.md`).

## 1. HTTP

| Метод | Путь | Назначение |
|---|---|---|
| POST | `/xiaozhi/ota/` | OTA: параметры подключения + `server_time` + `firmware` (+ `activation` при включённой активации) |
| POST | `/xiaozhi/ota/activate` | активация устройства v1 (code pending `202` → `200`) / v2 (eFuse `HMAC-SHA256` challenge-response) |
| GET, HEAD | `/xiaozhi/ota/firmware/<32 hex>.bin` | потоковая раздача прошивки ESP-IDF с явным `Content-Length` |
| GET, HEAD | `/xiaozhi/ota/assets/<32 hex>.bin` | потоковая раздача бандла ассетов (LVGL / BundleFS / raw) с явным `Content-Length` |
| POST | `/xiaozhi/vision/explain` | локальный Vision/Explain для `self.camera.take_photo` (`multipart/form-data` с `question` и `file`) |
| POST | `/xiaozhi/device-media/upload/<64 hex>.jpg` | одноразовая загрузка JPEG-скриншота экрана от устройства (`multipart/form-data`, поле `file`) |
| GET, HEAD | `/xiaozhi/device-media/preview/<64 hex>.<ext>` | временная раздача изображения для `self.screen.preview_image` с явным `Content-Length` |
| GET | `/healthz` | `{"status":"ok"}` |
| GET | `/admin/` | HTML-оболочка админки (если админка включена, иначе 404) |
| * | `/admin/api/*` | JSON API под `Authorization: Bearer <admin.token>` |

Контракт админки: [ADMIN_API.md](ADMIN_API.md). Endpoint URL редактируемых настроек не допускают встроенные логин/пароль; MCP авторизация задаётся секретными headers. Курсор событий стабилен при append. Статистика учитывает сбой/таймаут TTS как `error`/`timeout` логического обращения; сообщения `tts start`/`tts stop` передаются по прежним правилам для WebSocket и MQTT+UDP.

### OTA `POST /xiaozhi/ota/`

Заголовки: `device-id` (обязателен), `client-id` (по умолчанию = device-id), `device-model`/`model` (или `board.type`/`model` из тела); версия — `device-version`/`application.version` (по умолчанию `0.0.0`). Тело — JSON (опционально).

Ответ:

```json
{
  "server_time": {"timestamp": 1766500000000, "timezone_offset": 480},
  "firmware": {"version": "1.0.0", "url": ""},
  "websocket": {"url": "ws://host:8000/xiaozhi/v1/", "token": "...", "version": 1}
}
```

или при включённом `mqttudp`:

```json
{
  "server_time": {"timestamp": 1766500000000, "timezone_offset": 480},
  "firmware": {"version": "1.0.0", "url": ""},
  "mqtt": {
    "endpoint": "host:1883",
    "client_id": "GID_<model>@@@<mac_safe>@@@<mac_safe>",
    "username": "<base64(JSON {\"ip\":\"unknown\"})>",
    "password": "<base64(HMAC-SHA256(mqtt_signature_key, client_id|username)) или \"\">",
    "publish_topic": "device-server",
    "subscribe_topic": "devices/p2p/<mac_safe>"
  }
}
```

`websocket.version` всегда передаётся явно (`1`, `2` или `3` из `server.ws_protocol_version`, дефолт `1`), чтобы откат устройства в NVS с v2/v3 на v1 работал корректно. Сервер `/xiaozhi/v1/` принимает все три версии независимо от значения в OTA.

`mac_safe` — `device-id`, в котором `:` заменено на `_`; `model_safe` — `device-model`, где `:` и пробел заменены на `_`.
Пароль MQTT подписывается при непустом `mqttudp.signature_key` **независимо** от `server.auth.enabled`.
Сервер также разбирает `Accept-Language`/`language`, `Serial-Number`, `Activation-Version`, `chip_model_name`, `flash_size`, `minimum_free_heap_size` (строка или число), `partition_table`, `ota.label`, `application.elf_sha256`, `protocol.features.mcp_20260728` и `User-Agent` (`BOARD/VERSION` fallback). Для отображения в админ-панели сохраняются фактически переданные поля OTA без затирания `Capabilities.MCP20260728` или `HelloUpdatedAt`. При включённой `ota.activation.enabled` неактивированные устройства получают блок `activation` (`message`, `challenge`, `timeout_ms`, и 6-значный ASCII `code` для ручного подтверждения) без блоков `websocket`/`mqtt`; в `strict_v2` запросы v1 получают `403`. При `enforce_transport: true` неактивированные устройства получают WS `403` и MQTT `CONNACK 5`.
Выбор прошивки учитывает per-device `target` (с одноразовым `force: 1` через `offered_at`) и `active` релиз по `(board_model, chip_model)`, проверяя `size <= ota_partition_size` и `len(url) <= 255`. Сравнение dot-версий (`CompareDotVersion`) трактует завершающие нулевые сегменты как равные (например, `2.5.4.0 == 2.5.4`), что консервативнее `Ota::IsNewVersionAvailable` в прошивке и исключает лишние перепрошивки.
Из `hello` сохраняются только согласованные `audio_params`, `ws_protocol_version` (для WebSocket) и флаги `features` (`aec`, `mcp`, `mcp_20260728`, `udp_probe`, `glyph_push`), а также согласованные `mcp_protocol_version` и `vision_capable`, без сырых payload и секретов. Wire-формат сообщений не изменён.

Токен WebSocket (upstream HMAC, не JWT):

```
token = base64url_nopad(HMAC-SHA256(server.auth.secret, client_id + "|" + device_id + "|" + ts)) + "." + ts
```

Выдаётся, если `server.auth.enabled` и (`allowed_devices` пуст или устройство не в списке). Устройство из `allowed_devices` допускается без токена.

### Активация `POST /xiaozhi/ota/activate`

Заголовки: `Device-Id` (обязателен), `Activation-Version` (`1` или `2`, по умолчанию `1`), `Serial-Number` (обязателен для v2).

Тело запроса:
- v1: `{}` (или пустое тело).
- v2: плоский JSON (без обёртки `Payload`), соответствующий `xiaozhi-esp32` (`main/ota.cc`, `docs/ota.md` §4):

```json
{
  "algorithm": "hmac-sha256",
  "serial_number": "EXAMPLE-SERIAL-0001",
  "challenge": "22222222-3333-4444-8555-666666666666",
  "hmac": "<64 lowercase hex HMAC-SHA256(key, challenge)>"
}
```

Ответы:
- `200` — устройство активировано (или активация выключена / устройство в `allowed_devices`);
- `202` — активация ожидает подтверждения (в `mode: "code"` `challenge` сохраняется между опросами устройства до привязки/TTL/ротации);
- `400` — отсутствует `Device-Id` или нет активного `pending`;
- `401` — неверный HMAC, `challenge`, `algorithm`, `serial_number` или неизвестный ключ в `hmac_auto`/`strict_v2`;
- `403` — попытка v1-активации в `mode: "strict_v2"`;
- `429` — превышен лимит неудачных попыток (20/мин на `(IP, device_id)`). Активированные устройства проверяются до лимита и получают `200`.

## 2. WebSocket `/xiaozhi/v1/`

Заголовки/query: `device-id` (обязателен), `client-id`, `authorization: Bearer <token>`, `Protocol-Version` (`1|2|3`; заголовок приоритетно, query `Protocol-Version`/`protocol-version`). Невалидное значение → HTTP `400`.
Проверка auth: если `allowed_devices` непуст и устройство в списке — доступ без токена; иначе нужен валидный токен (подпись + срок `expire_seconds`, по умолчанию 30 дней).

Лимиты: JSON ≤ 64 КиБ; бинарный фрейм `opus` ≤ 8 КиБ; `pcm` ≤ 32000 байт (нечётный хвост обрезается, превышение — дроп).

### Handshake

Устройство → сервер:

```json
{"type":"hello","version":1,"transport":"websocket",
 "audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},
 "features":{"aec":false,"mcp":true,"mcp_20260728":true,"glyph_push":true},
 "text_font":{"bundle":"noto-v1","charset":"common","size":20,"bpp":4}}
```

Сервер → устройство:

```json
{"type":"hello","version":1,"transport":"websocket","session_id":"<hex>",
 "audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}
```

Версия WebSocket согласуется по `Protocol-Version` и `hello.version`: при расхождении или значении вне `{1,2,3}` сервер отправляет `{"type":"error","message":"unsupported websocket protocol version"}` и закрывает сессию; отсутствие обоих → v1. Ответ содержит согласованную версию в `version`. Формат `pcm` эхом возвращается как `pcm` (вход s16le 16 кГц моно; выход 16 или 24 кГц согласно `audio.output_sample_rate`). В `hello.audio_params` сервер возвращает согласованные `sample_rate` (`16000|24000`) и `frame_duration` (`20|40|60`) из `audio.*`. До `hello` остальные сообщения игнорируются.

Бинарные фреймы: v1 — сырой payload; v2 — 16-байтный BE заголовок `BinaryProtocol2` (`version=2, type, reserved, timestamp, payload_size`); v3 — 4-байтный BE `BinaryProtocol3` (`type, reserved, payload_size`). На входе `type=0` — Opus-аудио (в v2 с `timestamp`), `type=1` — JSON (лимит `MaxJSONBytes`), неизвестные `type` дропаются. На выходе сервер всегда шлёт `type=0`; JSON всегда текстовыми фреймами.

### Сообщения сервер → устройство

- `{"type":"stt","text":"...","session_id":"...","glyph_push":{...}}` (`glyph_push` добавляется только при `glyph_push.enabled: true`, `features.glyph_push: true` и наличии недостающих глифов в подходящем CBIN v1 профиле)
- `{"type":"tts","state":"start","session_id":"..."}`
- `{"type":"tts","state":"start|sentence_start|stop","session_id":"...","text":"...","glyph_push":{...}}` (сообщение `tts start` отправляется сразу после `stt`, до первого `sentence_start`; прошивка принимает аудио-кадры только после него)
- `{"type":"llm","emotion":"<name>","text":"<emoji>","session_id":"..."}` — одна из 21 канонической эмоции `noto_emoji.h`. При `chat.emotions.enabled: true` (дефолт `false`) добавляется системная инструкция для `[emotion:<name>]`, при старте хода шлётся `"thinking"` (в `startConfirmResume` — рядом с `tts start`), неизвестный тег заменяется на `"neutral"`, отсутствие тега сохраняет предыдущую эмоцию. Теги `[emotion:...]` всегда вырезаются перед TTS и историей, даже при `chat.clean_tts_text: false`.
- `{"type":"alert","status":"...","message":"...","emotion":"..."}` — всплывающее предупреждение со звуком (все 3 строковых поля обязательны).
- `{"type":"system","command":"reboot"}` — системная команда (поддерживается только `"reboot"`).
- `{"type":"custom","payload":{...}}` — произвольный JSON-объект (до 16 КиБ).
- `{"type":"notify","audio_url":"...","subtitles":[{"start_ms":0,"text":"..."}]}` — асинхронное голосовое уведомление для устройства в `Idle` (включая idle MQTT без UDP-сессии и idle WS). При синтезе из текста сервер кодирует mono Ogg Opus (RFC 3533/7845, `OpusHead` + `OpusTags` с `granule=0`, `PreSkip=312`, CRC-32) и раздаёт по временному URL `GET|HEAD /xiaozhi/notify/<64 hex>.ogg` (`Content-Type: audio/ogg`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`).
- `{"type":"pong","timestamp":"YYYY-MM-DD HH:MM:SS"}`
- `{"type":"error","message":"..."}`
- бинарные фреймы: `opus` — пакеты SILK WB 16 кГц или SWB CELT 24 кГц с длительностью `audio.frame_duration_ms` (20/40/60 мс; для 24 кГц 40/60 мс используется RFC 6716 Code 2/Code 3), `pcm` — s16le с согласованными частотой и длительностью кадра. Темп отправки соответствует `frame_duration` (первые 2 кадра — немедленный бурст). В WS v2 в каждом исходящем кадре передаётся строго монотонный ненулевой `timestamp` (мс); в MQTT+UDP — в заголовке UDP-пакета.

Порядок сообщений при ответе: `stt` → `tts start` (сразу после `stt`, до первого предложения) → для каждого предложения `tts sentence_start` + бинарные аудио-кадры → `tts stop`. Прошивка xiaozhi-esp32 переходит в состояние `speaking` и начинает принимать TTS-аудио только после `{"type":"tts","state":"start"}`; без этого сообщения бинарные кадры игнорируются устройством. При `abort`/barge-in или ошибке провайдера сервер отправляет `tts stop`, даже если `tts start` уже был отправлен.

### Сообщения устройство → сервер

- `{"type":"listen","state":"start|stop|detect","mode":"auto|manual|realtime","text":"..."}`
  - `start` — сброс аудиосостояний и буферов; `stop` — завершить накопленную реплику (manual/VAD); `detect` — сброс + обработка по `chat.wake_word.mode`: `"llm"` (дефолт, обратная совместимость — текст передаётся в LLM), `"reply"` (озвучка `reply_text` через TTS без вызова LLM и без записи в историю) или `"ignore"` (сброс аудио/VAD и опциональная эмоция). При непустом `chat.wake_word.phrases` режим применяется только к совпавшим фразам.
- `{"type":"abort","reason":"..."}` — прерывание (см. §3). При `reason: "wake_word_detected"` сервер немедленно отменяет активный ход в обход `lateAbortUntil`, сбрасывает аудио/VAD (`asrEpoch++`) и фиксирует причину `"wake_word_detected"`; без `reason` сохраняется гибридный контракт `Q15=B`.
- `{"type":"ping"}` → `pong`.
- `{"type":"mcp","session_id":"...","payload":{"jsonrpc":"2.0","id":1,"method":"server/discover|initialize|tools/list|tools/call","params":{...}}}` — JSON-RPC 2.0 запросы MCP устройства (подробности в §4). Ответ устройства — `{"type":"mcp","payload":{"jsonrpc":"2.0","id":1,"result":{...}}}` (или `error`).
- `{"type":"goodbye"}` — закрыть сессию.

### Аудио

- Вход `opus`: Opus-пакет 16 кГц (ожидается 60 мс = 960 сэмплов), декодируется `pion/opus`.
- Вход `pcm`: сырой s16le 16 кГц моно; в `manual`-режиме накапливается до `listen stop`, в `auto/realtime` — VAD-сегментация.
- VAD: энергетический детектор (средняя |амплитуда| ≥ `vad.energy.threshold`); пороги `speech_frames`/`silence_frames`/`pre_roll_frames` считаются в сэмплах (шаг 60 мс = 960 сэмплов @ 16 кГц), поэтому входящие кадры 20/40 мс и короткие PCM-кадры не укорачивают окна; `min_utterance_ms` — минимальная длина реплики.

### Real-time, серверный AEC и barge-in

- `listen.mode: "realtime"` означает full-duplex прослушивание (в отличие от `auto`/`manual`).
- Серверный AEC (`audio.aec.enabled: true`) активируется только при `listen.mode: "realtime"`, `features.aec: true` в `hello` и наличии timestamp в транспорте (WS v2 или MQTT+UDP). На WS v1/v3 пишется `warn` и AEC не включается. Чистый Go частотно-доменный PBFDAF/MDF адаптивный фильтр (radix-2 FFT, блоки 64 сэмпла = 4 мс) синхронизируется по timestamp с референсным 16 кГц PCM воспроизведённых кадров; `audio.aec.filter_length_ms` (64..512), `step_size`, `suppress_db`.
- `chat.barge_in: "asr"` (дефолт) — ASR-barge-in в `auto`/`realtime`; `chat.barge_in: "vad"` дополнительно прерывает активный ход в `realtime` сразу при переходе VAD в речь (`aborted`, reason `vad_barge_in`) и ведёт себя как `asr` для `listen detect`/ASR-результатов; `chat.barge_in: "none"` отключает barge-in; `manual` всегда игнорирует barge-in.

## 3. Состояние реплик, abort и barge-in

- `nextTurnID` — монотонный генератор; новая реплика: `nextTurnID++`, `currentTurnID = nextTurnID`.
- `currentTurnID` — активная реплика (`thinking`/`tool`/`confirm`/`radio`/`speaking`), `0` в простое / после abort / завершения.
- `lastPlayingTurnID` — `turnID` последнего аудиопотока: выставляется, когда первый аудио-чанк реплики готов к отправке; **не сбрасывается** при abort/завершении/простое.
- `lateAbortUntil` — окно игнорирования позднего `abort` (`chat.abort_late_window`, по умолчанию `500ms`), выставляется при старте реплики **после ASR barge-in** и сбрасывается при обычном старте и `startConfirmResume`.
- Явный `abort` (гибридный контракт `Q15=B`):
  1. если `currentTurnID == 0` → очищается отложенное confirm-состояние (`pending` и его `PlaybackRequest`) **без** отправки `tts stop`;
  2. если `currentTurnID != 0` и `now < lateAbortUntil && lastPlayingTurnID != 0 && lastPlayingTurnID != currentTurnID` и фаза хода `phaseThinking` → поздний abort игнорируется;
  3. иначе (вне окна `abort_late_window` либо в фазах `phaseTool`/`phaseConfirm`/`phaseRadio`) → немедленная отмена активной реплики: `cancel(turnCtx)`, `media.Cancel(token)`, очистка очередей, `tts stop`, `currentTurnID=0`.
- После confirm-паузы (`tts stop`) возобновление хода (`startConfirmResume` для **обеих** веток — согласия и отказа) обязательно отправляет новый `{"type":"tts","state":"start","session_id":"..."}` без повторного `stt`.
- Для онлайн-радио (`Q14=B`) сервер после TTS-ответа LLM без промежуточного `tts stop` отправляет `tts sentence_start` с названием станции и стримит 60 мс кадры Opus/PCM; `tts stop` отправляется по завершении, ошибке, `max_minutes` или отмене потока.
- Режим «Hi ESP → тишина → команда» для WHA103 требует прошивки с `CONFIG_WAKE_WORD_DETECTION_IN_SPEAKING=y` и моделью `wn9s_hiesp`. Во время радио прошивка пытается распознавать фразу локально, сохраняя uplink выключенным; при срабатывании отправляет существующий `abort` с `reason: wake_word_detected`, очищает буфер воспроизведения и переходит к обычному `listen start`. Пользователь произносит команду после popup/индикации Listening. В фазе радио сервер уже отменяет ход по этому abort; `chat.barge_in: none` можно сохранить. Одна настройка `barge_in: asr` не включает микрофон прошивки при playback. Постоянное распознавание «стоп» поверх радио/AEC в этот режим не входят. Акустическая проверка на WHA103 выявила насыщение микрофона при громком радио и отсутствие надёжного срабатывания Hi ESP; надёжный fallback — кнопка: она отправляет `abort`, останавливает поток, после чего следующая голосовая команда распознаётся обычным ASR.
- ASR-barge-in (`chat.barge_in: "asr"`, по умолчанию; режим не `manual`): новая распознанная реплика при `currentTurnID != 0` отменяет текущую реплику (очереди, `tts stop`) и запускает новую. В `manual` или `barge_in: "none"` новая реплика во время активной игнорируется.
- `barge_in: "vad"` (opt-in) в `listen.mode: "realtime"` включает VAD-barge-in: при `features.aec: true` и активном transport timestamp (WS v2 или MQTT+UDP) сервер может применять чистый Go серверный AEC (`audio.aec.enabled: true`), либо эхо подавляет device-AEC прошивки (`CONFIG_USE_DEVICE_AEC`). Без AEC/features VAD-эхо TTS может ложно прерывать ответ — используйте `chat.barge_in: "asr"` или `none`. `features.aec` логируется и сохраняется в реестре устройств.

## 4. MQTT+UDP

### MQTT

- Брокер встроен в процесс (`mqttudp.mqtt_listen`). Поддерживается MQTT 3.1.1 (level 4) / 3.1 (level 3), QoS 0/1; QoS 2 и level 5 закрывают соединение.
- CONNECT: `client_id` = `GID_<model>@@@<mac_safe>@@@<uuid>` (3 непустые части через `@@@`), `username` = base64(JSON-объект). Если `mqttudp.signature_key` непуст — `password` обязан совпадать с `base64(HMAC-SHA256(key, client_id + "|" + username))`; иначе legacy-режим (пароль не проверяется, предупреждение в лог на старте).
- ACL: публикация разрешена только в `device-server`; подписка — только на `devices/p2p/<mac_safe>` из `client_id`. Нарушение — закрытие соединения. Прошивка `xiaozhi-esp32` не отправляет явный пакет `SUBSCRIBE`, поэтому брокер неявно маршрутизирует `devices/p2p/<mac_safe>` для каждого аутентифицированного `CONNECT`-подключения (явный `SUBSCRIBE`/`UNSUBSCRIBE` также поддерживается).
- Устройство публикует JSON-сообщения в `device-server` (те же `hello`/`listen`/`abort`/`goodbye`); сервер публикует JSON в `devices/p2p/<mac_safe>`.

### Hello (MQTT)

Устройство → сервер (QoS 0/1, topic `device-server`):

```json
{"type":"hello","version":3,"transport":"udp",
 "audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},
 "features":{"udp_probe":true}}
```

- `version` обязан быть `3` (иначе соединение закрывается).
- `audio_params.format` — только `opus` (`pcm` → `error` + закрытие).
- `features`: если присутствует — обязан быть JSON-объектом; `features.udp_probe` — boolean. Невалидно → `{"type":"error","message":"invalid features: ..."}` + закрытие.
- Probe включается только при `mqttudp.udp_probe.enabled == true && features.udp_probe === true`; отсутствие `features` или `udp_probe:false` → legacy-режим (probe выключен, `features` в ответе нет).

Сервер → устройство (publish в `devices/p2p/<mac_safe>`):

```json
{"type":"hello","version":3,"session_id":"...","transport":"udp",
 "udp":{"server":"host","port":8884,"encryption":"aes-128-ctr",
        "key":"<32 hex>","nonce":"<32 hex>"},
 "audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},
 "features":{"udp_probe":true}}
```

- `key` — 16 случайных байт (hex).
- `nonce` — hex заголовка, сформированного `generateUdpHeader(0,0,0)`: `01 00 00 00 <connectionId BE4> 00000000 00000000` (содержит `connectionId` в байтах 4–7).
- `features` присутствует только при включённом probe.

### UDP-аудио

Заголовок 16 байт (big-endian):

| Смещение | Размер | Поле |
|---|---|---|
| 0 | 1 | type = `0x01` (audio), `0x02` PING, `0x03` PONG |
| 1 | 1 | flags = `0x00` |
| 2 | 2 | payloadLen (uint16) |
| 4 | 4 | connectionId (uint32) |
| 8 | 4 | timestamp (uint32, мс) |
| 12 | 4 | sequence (uint32) |

- Аудио-датаграмма: `header || AES-128-CTR(payload, key, IV=header)`. Проверка `len(datagram) == 16 + payloadLen`, `payloadLen ∈ [1, 1200]`, датаграмма ≤ 2048 байт.
- `connectionId` привязывает пакет к сессии. Адрес/порт устройства фиксируется по первому валидному пакету (пакеты с другого адреса дропаются).
- Sequence-фильтр wrap-safe: принимается первый пакет или `int32(seq - lastSeq) > 0`; иначе дроп.
- AES-CTR не аутентифицирует payload (как в upstream gateway): неверный ключ даёт мусор без ошибки; Opus-декодер обычно такой мусор отбрасывает, но это не криптографическая проверка.
- Исходящее аудио: `timestamp = now_ms mod 2^32`, `sequence` инкрементируется на пакет.
- Probe v2 (32 байта): `type=0x02|0x03, flags=0, payload_len=16, ssrc=connectionId, reserved=0, probe_seq>=1, tag=HMAC-SHA256(key, header[0:16])[0:16]`. На валидный PING сервер отвечает PONG с теми же `ssrc`/`probe_seq`; невалидный тег/поля — дроп.
- Сессия закрывается по `goodbye`, разрыву MQTT, `udp_timeout` без валидных пакетов или `chat.idle_timeout`.

## 5. MCP устройства, Vision и административные инструменты

- **Версии:** сервер поддерживает современную ревизию MCP `2026-07-28` (`server/discover`, per-request `_meta`, `extensions`, `ttlMs`/`cacheScope`, `result.isError`, прямой `ImageContent`) и legacy `2024-11-05` (`initialize` + `capabilities.vision`). При `features.mcp_20260728: false` сразу выполняется legacy `initialize`. Иначе отправляется `server/discover` с целочисленным id и `_meta`; fallback на legacy допускается только при ошибке `-32601` или явном `supportedVersions` без `2026-07-28`, но с `2024-11-05`. Таймаут, обрыв, битый JSON, `-32022` и прочие ошибки завершают warmup без downgrade.
- **Каталог для LLM:** `tools/list` всегда запрашивается с `withUserTools: false`; инструменты с `annotations.audience: ["user"]` дополнительно фильтруются, даже если устройство вернуло их вопреки фильтру. Кэш model-facing каталога обновляется лениво по `ttlMs` (при `-32602` на курсоре список перечитывается с первой страницы). Список для админки запрашивается отдельно с `withUserTools: true` и не расширяет каталог LLM.
- **Транспорт и warmup:** на MQTT `server/discover`/warmup запускается на `CONNECT` (включая idle-устройства без UDP-сессии) с `session_id: ""`; тот же `DeviceClient` переиспользуется голосовой сессией (при `hello` получает её `session_id` и сбрасывается условно `ClearSessionID` при завершении сессии, не затирая id новой сессии, но закрывается только при отключении MQTT). Завершение голосовой сессии на MQTT отсоединяет только UDP-entry/сессию, сохраняя MQTT-соединение и connection-level `DeviceClient`; повторный `hello` на том же соединении перезапускает сессию аналогично (старая сессия отсоединяется, соединение не закрывается). На WebSocket клиент создаётся после `hello` и регистрируется в `sessionreg` для админки. MQTT-клиент читает актуальные `vision.*`/таймауты из текущего snapshot после reload.
- **Vision:** для `2026-07-28` URL и токен передаются в каждом `tools/call` `self.camera.take_photo` в `params._meta["io.modelcontextprotocol/clientCapabilities"].extensions["me.xiaozhi/vision"]` (`url`, опционально `token`, TTL ~60 с). Для legacy `2024-11-05` они передаются в `initialize.params.capabilities.vision` (TTL ~2 ч); при остатке < 1 ч сервер проактивно повторяет идемпотентный `initialize` на `hello`/новой сессии (включая заимствованный MQTT-клиент) и перед вызовом камеры.
- **`POST /xiaozhi/vision/explain`:** локальный эндпоинт активен при `vision.enabled: true` и `vision.provider: "openai"`. Принимает `multipart/form-data` (`question`, `file` JPEG/PNG/WebP ≤ `vision.max_image_bytes`) и заголовки `Device-Id`, `Client-Id`, `Authorization: Bearer <HMAC-токен>`. Токен привязан к нормализованному `Device-Id` (`:` ↔ `_`). Успех: `200 {"success":true,"text":"..."}`; ошибки: `400` (multipart/формат/пустой файл), `401`, `404` (локальный Vision выключен), `405`, `413`, `429` (превышен `vision.max_concurrency`), `502`/`504` (ошибка/таймаут VLM). Вызов VLM идёт через `netguard` (`Proxy: nil`, anti-SSRF, запрет cross-origin редиректов); фото, вопрос, ответ и токены не логируются.
- **Device media:** `POST /xiaozhi/device-media/upload/<64 hex>.jpg` принимает одноразовый JPEG для `self.screen.snapshot` (слот живёт `60s`, всего до 16 слотов / 16 МиБ, один файл ≤ 2 МиБ). `GET|HEAD /xiaozhi/device-media/preview/<64 hex>.<ext>` отдаёт временное изображение для `self.screen.preview_image` с точным `Content-Length` (явный, не chunked) и `Cache-Control: no-store`.
- **Привилегированные user-only инструменты:** `self.get_system_info`, `self.reboot`, `self.upgrade_firmware`, `self.screen.get_info`, `self.screen.snapshot`, `self.screen.preview_image`, `self.assets.set_download_url` и кастомные user-only инструменты доступны только через Admin API/UI (см. `docs/ADMIN_API.md`) и никогда не попадают в голосовой каталог LLM.
