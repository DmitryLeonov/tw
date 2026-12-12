# Territory Wars — HTTP API Contract

## 1. Общие правила

- Все маршруты префиксированы `/api/v1/` (кроме `/health` и `/ws`).
- Неизвестный путь с префиксом `/api/v1/` — `404` с телом
  `{"error": "unknown endpoint"}` (`application/json`), а не HTML вьюера.
  Это касается и неизвестных путей под `/api/v1/viewer/` (кроме трёх
  эндпоинтов вьюера — §12): HTML-страница отдаётся только для путей вне
  `/api/v1/` (audit #115).
- Все JSON-поля используют `snake_case`.
- Ответы сервера — `application/json`.
- Для REST-эндпоинтов токен передаётся только через `Authorization: Bearer
  <token>` header; query parameter `?token=` поддерживается исключительно для
  подключения по WebSocket (раздел с `/ws`) — приоритет у кода (audit #116).
- Размер тела запроса ограничен 4096 байт (`http.MaxBytesReader`) для всех
  POST-эндпоинтов. Превышение объявленного размера (`Content-Length`) — `413`;
  на эндпоинтах с JSON-телом превышение проявляется как ошибка парсинга — `400`
  (кроме `POST /join`, где превышение тела означает слишком длинное имя и
  сопровождается JSON-ошибкой про лимит имени, §3).
- Управляющие (консольные) эндпоинты `POST /api/v1/start`, `POST /api/v1/stop`,
  `POST /api/v1/pause`, `POST /api/v1/resume` доступны только с localhost
  (`127.0.0.1`, `::1`, `localhost`). Запрос с любого другого адреса получает `403` с телом
  `forbidden — console commands allowed from localhost only` (у `start`/`stop`
  — plain text, у `pause`/`resume` — JSON `{"error": "..."}`).

## 2. Health Check

```
GET /health
```

**Ответ (200 OK):**

```json
{
  "status": "ok"
}
```

**Аутентификация:** не требуется.

## 3. Регистрация игрока (Join)

```
POST /api/v1/join
Content-Type: application/json
Body: {"name": "PlayerName"}
```

**Ограничения:**
- `name` — не более 4096 байт (лимит объявлен в спеке и проверяется движком
  при регистрации, поэтому он действует и для встроенных ботов). Превышение —
  `400` с телом `{"error": "request body too large — player name must be at
  most 4096 bytes"}`: имя, нарушающее лимит, всегда превышает и лимит тела
  запроса (§1), поэтому отклоняется на этом уровне. Практический максимум
  имени с учётом JSON-обёртки `{"name":"…"}` — 4085 байт.
- `name` trim-ится (пробелы по краям удаляются).
- `name` должен быть уникален в рамках матча.
- Максимум `max_players` игроков (по умолчанию 30).
- Join возможен только до начала матча: `start` закрывает окно регистрации,
  и до завершения матча (штатного или через `stop`) новые клиенты не
  допускаются (§7, ответ 409 «game already started»). После `stop` токены
  инвалидируются, окно открывается снова, игроку нужен новый Join.
- Клиент, зарегистрировавшийся до старта и отключившийся до начала матча,
  удаляется из игры полностью (слот, токен и базовая клетка освобождаются);
  отключённый во время матча сохраняется в статистике с возможностью
  реконнекта (§11).

**Ответ (201 Created):**

```json
{
  "player_id": "p01",
  "token": "a1b2c3d4e5f6...",
  "websocket_url": "/ws"
}
```

- `player_id` — уникальный идентификатор игрока (строка, `pNN`). Номер
  монотонно растёт в рамках процесса сервера и не используется повторно —
  ни после удаления игрока, ни после остановки матча.
- `token` — 48-символьный hex (randomHex(24) → crypto/rand). Используется для всех последующих запросов.
- `websocket_url` — всегда `/ws`.

**Ответ (409 Conflict):**

```json
{
  "error": "match is full"
}
```

или

```json
{
  "error": "player name \"Alice\" already registered as p01"
}
```

или (если сервер находится в остановленном состоянии, а также после
окончания матча — до `/stop` или `/start`, которые сбрасывают флаг)

```json
{
  "error": "game stopped — restart to play again"
}
```

или — матч уже идёт, окно регистрации закрыто до его завершения:

```json
{
  "error": "game already started — new players can join only before the start"
}
```

или — `name` пуст (после trim):

```json
{
  "error": "player name is required"
}
```

**Ответ (400 Bad Request):**

```
invalid JSON
```

**Ответ (405 Method Not Allowed)** — запрос не `POST`, plain text:

```
method not allowed
```

## 4. Наблюдение (State)

```
GET /api/v1/state
Authorization: Bearer <token>
```

**Ответ (200 OK):**

```json
{
  "match_id": "string",
  "player_id": "p01",
  "turn": 5,
  "game_over": false,
  "width": 40,
  "height": 40,
  "energy": 5,
  "score": 0,
  "cells": [
    {
      "x": 0,
      "y": 0,
      "owner": "p01",
      "health": 5,
      "type": "base"
    }
  ],
  "players": [
    {
      "player_id": "p01",
      "name": "PlayerName",
      "x": 0,
      "y": 0,
      "score": 0,
      "energy": 5,
      "territory": 1,
      "connected": true,
      "eliminated": false
    }
  ],
  "available_actions": ["expand", "attack", "fortify", "pass"],
  "expand_targets": [{"x": 1, "y": 0}]
}
```

**Поля Observation:**

| Поле | Тип | Описание |
|------|-----|----------|
| `match_id` | string | Уникальный идентификатор матча |
| `player_id` | string | ID текущего игрока |
| `turn` | int | Текущий ход (0 — первый ход; до старта игры также 0) |
| `game_over` | bool | true, если игра окончена |
| `width` | int | Ширина карты |
| `height` | int | Высота карты |
| `energy` | int | Текущая энергия игрока |
| `score` | int | Текущий счёт игрока |
| `cells` | Cell[] | Все клетки на карте |
| `players` | PublicPlayer[] | Все игроки |
| `available_actions` | string[] | Доступные типы действий |
| `expand_targets` | Point[] | Координаты соседних нейтральных клеток (опционально, отсутствует при пустом списке) |
| `attack_targets` | Point[] | Координаты соседних вражеских клеток (опционально, отсутствует при пустом списке) |
| `fortify_targets` | Point[] | Координаты всех своих клеток — без фильтра по health и соседству (опционально, отсутствует при пустом списке) |

**Поля Cell:**

| Поле | Тип | Описание |
|------|-----|----------|
| `x` | int | Координата X |
| `y` | int | Координата Y |
| `owner` | string | ID владельца (опционально, отсутствует у нейтральных клеток — `omitempty`; пустой строки в JSON не бывает) |
| `health` | int | Здоровье клетки (normal=3, base=5, макс=7) |
| `type` | string | Тип: `base`, `normal`, `resource` |

**Поля PublicPlayer:**

| Поле | Тип | Описание |
|------|-----|----------|
| `player_id` | string | ID игрока |
| `name` | string | Имя игрока |
| `x` | int | Координата X |
| `y` | int | Координата Y |
| `score` | int | Счёт |
| `energy` | int | Энергия |
| `territory` | int | Количество клеток под контролем |
| `connected` | bool | Подключён ли игрок |
| `eliminated` | bool | Исключён ли игрок: true, если после разрешения хода он не контролирует ни одной клетки; такой игрок не участвует в разрешении действий и не получает доход; его действия отклоняются с ERROR, а ход разрешается досрочно, как только отправят действия все не исключённые игроки |

**Ответ (401 Unauthorized):**

```
unauthorized
```

**Ответ (400 Bad Request):**

```
<error message>
```

## 5. Таблица лидеров (Leaderboard)

```
GET /api/v1/leaderboard
```

**Ответ (200 OK):**

```json
{
  "status": {
    "match_id": "string",
    "turn": 5,
    "max_turns": 200,
    "game_over": false,
    "players": 3,
    "max_players": 20,
    "pending_actions": 1
  },
  "leaderboard": [
    {
      "player_id": "p01",
      "name": "PlayerName",
      "x": 0,
      "y": 0,
      "score": 0,
      "energy": 5,
      "territory": 1,
      "connected": true,
      "eliminated": false
    }
  ],
  "results": [
    {
      "turn": 5,
      "player_id": "p01",
      "action": {
        "type": "expand",
        "target": {"x": 1, "y": 0}
      },
      "accepted": true
    }
  ]
}
```

- `status` — краткое состояние матча (ключ `stopped` отсутствует).
- `leaderboard` — список игроков (`PublicPlayer`), отсортированный по
  `territory` (убывание), при равенстве — по `score` (убывание), при равенстве
  обоих — по имени (алфавит), затем по `player_id` (audit #108).
- `results` — результаты всех действий за все ходы (`reason`
  отсутствует, если пуст).

**Ответ (405 Method Not Allowed):**

```
method not allowed
```

**Аутентификация:** не требуется.

## 6. Результаты (Results)

```
GET /api/v1/results
```

**Ответ (200 OK):**

```json
{
  "turn": 5,
  "leaderboard": [...],
  "results": [...]
}
```

- `turn` — текущий номер хода.
- `leaderboard` — список игроков, отсортированный по `territory`
  (убывание), при равенстве — по `score` (убывание).
- `results` — результаты всех действий за все ходы.

**Ответ (405 Method Not Allowed):**

```
method not allowed
```

## 7. Старт игры (Start)

```
POST /api/v1/start
```

**Ответ (200 OK):**

```json
{
  "status": "game started"
}
```

или

```json
{
  "status": "game already started"
}
```

**Поведение:**
- Игра НЕ начинается автоматически.
- `StartGame()` закрывает `gameStarted` channel, разрешая ходы.
- Запускает ботов для заполнения оставшихся слотов (`max_players - human_players`).
- Боты регистрируются через `engine.Join()` и подключаются к RoundManager.
- Старт запрещён, если в игре нет ни одного участника и боты не включены в конфигурации
  (иначе матч только зря израсходовал бы `max_turns`).
- После старта закрывается окно регистрации: `POST /api/v1/join` отвечает 409,
  пока матч не завершён (штатно или через `stop`) — см. §3.
- Завершённый матч (достигнут `max_turns`) не может быть «перезапущен» этим запросом:
  сначала нужно остановить его (`POST /api/v1/stop` или Enter в консоли), который сбрасывает
  состояние движка, токены и соединения.

**Ответ (409 Conflict)** — нет зарегистрированных участников:

```json
{
  "error": "cannot start: no players registered"
}
```

или — матч уже завершён и требует остановки перед новым стартом:

```json
{
  "error": "game is over — stop the match before starting a new one"
}
```

**Ответ (405 Method Not Allowed):**

```
method not allowed
```

**Ответ (403 Forbidden)** — запрос не с localhost (§1):

```
forbidden — console commands allowed from localhost only
```

## 8. Стоп игры (Stop)

```
POST /api/v1/stop
```

**Ответ (200 OK):**

```json
{
  "status": "game stopped"
}
```

**Поведение (полная последовательность):**

1. `engine.ClearTokens()` — инвалидация всех токенов.
2. `rounds.cleanupAll()` — закрытие всех WS-соединений.
3. `shutdownCancel()` — остановка Viewer monitoring goroutine.
4. `rounds.Stop()` — остановка RoundManager event loop.
5. `rounds.SaveResultsOnStop()` — сохранение результатов матча, остановленного
   до естественного конца (печать таблицы + файл). Пропускается, если матч ещё
   не вошёл в игровой цикл (остановка на регистрации) или если результаты уже
   сохранены завершившейся игрой. Сохранение сериализовано (`recordResults`
   под отдельным `saveMu`), поэтому одновременные `stop` и `quit` дают один
   комплект файлов (audit #111). Выполняется до `engine.Reset()`, поэтому в
   файл попадает фактическое состояние остановленного матча.
6. `engine.Reset()` — сброс состояния движка.
7. `engine.ClearPlayers()` — очистка игроков.
8. `resetGameStartedLocked()` — пересоздание `gameStarted` channel.
9. `botManager.Shutdown()` — остановка ботов.
10. `rounds.Restart()` — перезапуск RoundManager event loop.
11. `engine.ResetStopped()` — разрешение новой регистрации.
12. Пересоздание shutdown context + restart Viewer monitoring.

**После StopGame:**
- Все токены инвалидированы. Клиенты получают `unauthorized` при попытке подключения.
- Клиенты заново проходят `join` и продолжают игру с новым токеном
  (контракт `twclients/AGENTS.md` §13.2). Выходят они только если сервер
  недоступен на всём бюджете переподключений: пауза 2 с × `max_retries` (10)
  ≈ 20 с.
- Результаты остановленного матча сохраняются так же, как у завершившегося
  (пункт 5 последовательности выше).
- Регистрация снова открыта.

**Ответ (405 Method Not Allowed):**

```
method not allowed
```

**Ответ (403 Forbidden)** — запрос не с localhost (§1), plain text:

```
forbidden — console commands allowed from localhost only
```

## 9. Пауза (Pause)

```
POST /api/v1/pause
```

**Ответ (200 OK):**

```json
{
  "status": "game paused"
}
```

**Поведение:** Останавливает RoundManager event loop от обработки действий и продвижения ходов.
Пауза замораживает часы текущего хода: оставшееся до разрешения хода окно сохраняется
и отсчитывается дальше после `resume`, а не сгорает во время паузы. Клиенты продолжают
получать `STILL_ALIVE` (heartbeat) на паузе. Действия, отправленные во время паузы,
обрабатываются после возобновления в рамках того же хода.

**Ответ (405 Method Not Allowed):**

```json
{
  "error": "POST required"
}
```

**Ответ (403 Forbidden)** — запрос не с localhost (§1):

```json
{
  "error": "forbidden — console commands allowed from localhost only"
}
```

## 10. Возобновление (Resume)

```
POST /api/v1/resume
```

**Ответ (200 OK):**

```json
{
  "status": "game resumed"
}
```

**Поведение:** Снимает блокировку RoundManager event loop. Текущий ход получает остаток окна,
который оставался на момент паузы.

**Ответ (405 Method Not Allowed):**

```json
{
  "error": "POST required"
}
```

**Ответ (403 Forbidden)** — запрос не с localhost (§1):

```json
{
  "error": "forbidden — console commands allowed from localhost only"
}
```

## 11. WebSocket

```
ws://localhost:8080/ws?token=<token>
```

Сервер работает без TLS — только схема `ws://` (при внешнем доступе TLS
обеспечивается внешним прокси, если он разворачивается).

Токен передаётся через query parameter `?token=` или `Authorization: Bearer` header.

**Подключение:**

1. Клиент открывает WS-соединение с токеном.
2. Сервер аутентифицирует токен.
3. Сервер устанавливает `Connected = true` для игрока.
4. Сервер подключает клиента к RoundManager.
5. Сервер отправляет `CONNECTED` и начальное `OBSERVATION`.
6. Сервер запускает goroutine для отправки событий (ping каждые 25 секунд).

**Отправка действий (клиент → сервер):**

```json
{
  "type": "ACTION",
  "turn": 5,
  "actions": [
    {
      "type": "expand",
      "target": {"x": 1, "y": 0}
    }
  ]
}
```

**Поля ActionMessage:**

| Поле | Тип | Описание |
|------|-----|----------|
| `type` | string | Всегда `"ACTION"` |
| `turn` | int | Текущий ход |
| `actions` | Action[] | Список действий (одно действие за ход) |

Действия принимаются и на ходе 0, в том числе до старта игры: они ставятся
в очередь RoundManager и исполняются при первом разрешении хода. Ход 0 —
полноценный игровой ход, клиенты не должны ждать `turn > 0` (встроенные
боты действуют на ходе 0 на равных с внешними участниками).

**Приём событий (сервер → клиент):**

```json
{
  "type": "OBSERVATION",
  "turn": 5,
  "observation": {...}
}
```

**Типы событий:**

| Тип | Описание |
|-----|----------|
| `CONNECTED` | Подключение успешно |
| `OBSERVATION` | Снимок состояния игры |
| `ACTION_ACCEPTED` | Действие принято (отправляется игроку, который отправил действие) |
| `TURN_RESOLVED` | Раунд разрешён (отправляется всем подключённым) |
| `GAME_OVER` | Игра окончена |
| `ERROR` | Ошибка |
| `STILL_ALIVE` | Heartbeat сервера: рассылается каждые 3 секунды всем зарегистрированным игрокам (в ожидании старта, на паузе и во время матча), чтобы клиент отличал «сервер жив, ход ещё не разрешён» от зависшего соединения; несёт только `type` и `message` («server alive») |

**Поля Event** (кроме `type`, все поля имеют `omitempty` и отсутствуют, когда не используются):

| Поле | Тип | Описание |
|------|-----|----------|
| `type` | string | Тип события (всегда присутствует) |
| `turn` | int | Номер хода (`OBSERVATION`, `ACTION_ACCEPTED`, `TURN_RESOLVED`, `ERROR`) |
| `message` | string | Сообщение: текст ошибки (`ERROR`), статусные строки `CONNECTED` («connected to Territory Wars»), `GAME_OVER` («game has ended»), `STILL_ALIVE` («server alive») |
| `observation` | Observation | Снимок состояния (только `OBSERVATION`) |
| `results` | Result[] | Результаты хода (только `TURN_RESOLVED`) |

`CONNECTED` и `STILL_ALIVE` несут только `type` и `message`; `ACTION_ACCEPTED` —
только `type` и `turn`.

**Жизненный цикл события:**

1. **ACTION_ACCEPTED** — отправляется игроку, который отправил действие, сразу после принятия.
2. **TURN_RESOLVED** — транслируется всем подключённым клиентам при разрешении раунда.
3. **OBSERVATION** — отправляется каждому клиенту после TURN_RESOLVED.
4. **STILL_ALIVE** — heartbeat каждые 3 секунды всем зарегистрированным игрокам, независимо от фазы матча (ожидание старта / пауза / игра).

Инвариант: `ACTION_ACCEPTED → TURN_RESOLVED → OBSERVATION`.

**Ping/Pong:**

- Сервер отправляет `websocket.PingMessage` каждые 25 секунд.
- Клиент должен отвечать `websocket.PongMessage`.
- Без pong-ответов сервер закроет соединение (read deadline 120 секунд).

**Generation:**

- При каждом переподключении generation монотонно увеличивается.
- Старые соединения игнорируются (generation mismatch).
- `Disconnect(playerID, generation)` — отключение с проверкой generation.

**Политика отключения (разрыв WS):**

- Во время матча игрок остаётся зарегистрированным: территория, счёт и
  токен сохраняются, ходы для него проходят, реконнект возможен.
- До старта матча разрыв снимает регистрацию: слот, токен и базовая клетка
  освобождаются, имя можно занять заново (§3).

**Outbound queue:**

- Bounded channel (capacity 256).
- Переполнение → disconnect.

**Ограничения:**

- `ReadLimit` — 64 KB.
- `ReadBufferSize` / `WriteBufferSize` — 4096 байт.
- `CheckOrigin` — всегда true (CORS для локальной разработки).

## 12. Viewer API

### 12.1 HTML-страница

```
GET /
GET /viewer
```

**Ответ:** HTML-страница (`viewer.html`, встроен через `//go:embed`).

**Headers:**
- `Content-Type: text/html; charset=utf-8`
- `Cache-Control: no-cache, no-store, must-revalidate`
- `Pragma: no-cache`
- `Expires: 0`

Неизвестный путь вне `/api/v1/` (например `/foo`) тоже получает страницу
вьюера — это SPA-фолбэк. Неизвестный путь с префиксом `/api/v1/`, включая
пути под `/api/v1/viewer/`, отвечает JSON-404 из §1, а не HTML (audit #115).

### 12.2 Состояние игры (State)

```
GET /api/v1/viewer/state
```

**Ответ (200 OK):**

```json
{
  "match_id": "string",
  "turn": 5,
  "max_turns": 200,
  "game_over": false,
  "width": 40,
  "height": 40,
  "players": [
    {
      "id": "p01",
      "name": "PlayerName",
      "x": 0,
      "y": 0,
      "score": 0,
      "energy": 5,
      "territory": 1,
      "connected": true,
      "eliminated": false,
      "is_bot": false
    }
  ],
  "bot_players": [...],
  "cells": [
    {
      "x": 0,
      "y": 0,
      "owner": "p01",
      "type": "base",
      "health": 5
    }
  ],
  "history": [...]
}
```

**Аутентификация:** не требуется.

**Урезанный снимок:** когда ни одного игрока нет (до первого `join`, после
`stop`, или при гонке удаления игроков), возвращается сокращённый снимок:
`players` и `cells` — пустые массивы, `width`/`height` берутся из
конфигурации движка, поля `bot_players` и `history` **отсутствуют**.

В отличие от Observation (§4), клетки снимка вьюера всегда содержат поле
`owner` — у нейтральных клеток это пустая строка.

### 12.3 SSE-стриминг (Events)

```
GET /api/v1/viewer/events
```

**Ответ:** `text/event-stream`

**Формат SSE:**

```
event: state
data: {"match_id":"...","turn":5,...}

event: history
data: [{"turn":1,"player_id":"p01","player_name":"Bot-aggressive-1","action_type":"expand","accepted":true}]

```

**Типы событий:**

| Событие | Описание |
|---------|----------|
| `state` | Снимок состояния игры (структура как у `/api/v1/viewer/state`, включая урезанный вариант при отсутствии игроков) |
| `history` | История действий ботов |

**Headers:**
- `Content-Type: text/event-stream`
- `Cache-Control: no-cache`
- `Connection: keep-alive`
- `Access-Control-Allow-Origin: *`

**Поведение:**
- При подключении отправляется начальное `state` и `history`.
- `state` обновляется каждые 5 секунд или при разрешении хода.
- `history` обновляется при разрешении хода.
- Клиент отключается при закрытии соединения.

### 12.4 История ботов (History)

```
GET /api/v1/viewer/history
```

**Ответ (200 OK):**

```json
[
  {
    "turn": 1,
    "player_id": "p01",
    "player_name": "Bot-aggressive-1",
    "action_type": "expand",
    "accepted": true
  }
]
```

- Записывает действия встроенных ботов (`BotLogEntry`); `reason`
  отсутствует, если пуст. Координат цели в записи нет — только тип
  действия и результат принятия.
- `accepted` — фактический вердикт движка, а не факт приёма сообщения:
  для действий, прошедших валидацию подачи, запись создаётся при
  разрешении хода и совпадает с per-action `Result` из `TURN_RESOLVED`
  (действие могло быть отклонено на разрешении); для отказов уровня
  сообщения (устаревший ход, повторная подача, превышение per-player
  лимита необработанных действий) запись создаётся сразу с
  `accepted: false` и причиной отказа.

**Аутентификация:** не требуется.

## 13. Типы действий

| Тип | Стоимость | Описание |
|-----|-----------|----------|
| `expand` | 1 energy | Расширение на соседнюю нейтральную клетку |
| `attack` | 2 energy | Атака на соседнюю вражескую клетку |
| `fortify` | 2 energy | Укрепление своей клетки (+2 health, максимум 7; базовая health 3, база 5) |
| `pass` | 0 | Пропуск хода |

**Action:**

```json
{
  "type": "expand",
  "target": {"x": 1, "y": 0}
}
```

- `type` — тип действия.
- `target` — координаты цели (null для `pass`).

## 14. Результаты (Result)

```json
{
  "turn": 5,
  "player_id": "p01",
  "action": {
    "type": "expand",
    "target": {"x": 1, "y": 0}
  },
  "accepted": true
}
```

**Поля Result:**

| Поле | Тип | Описание |
|------|-----|----------|
| `turn` | int | Номер хода |
| `player_id` | string | ID игрока |
| `action` | Action | Действие игрока |
| `accepted` | bool | Принято ли действие |
| `reason` | string | Причина отклонения (отсутствует, если пусто) |

## 15. Конфигурация сервера

**Файл:** `twserver/config.json`

```json
{
  "port": 8080,
  "max_players": 30,
  "max_turns": 200,
  "width": 40,
  "height": 40,
  "turn_delay": "1s",
  "results_dir": "results",
  "logs_dir": "logs",
  "mark_rate": 10,
  "mark_threshold": 5,
  "bots_enabled": true,
  "bot_seed": 42,
  "bot_decision_timeout": "5s",
  "viewer_update_interval": "5s"
}
```

**Значения по умолчанию:**

| Поле | По умолчанию |
|------|-------------|
| `port` | 8080 |
| `max_players` | 30 (единая константа `server.DefaultMaxPlayers` для обоих путей запуска) |
| `max_turns` | 200 |
| `width` | 40 |
| `height` | 40 |
| `turn_delay` | 15s (невалидное значение или ≤ 0 — ошибка запуска) |
| `results_dir` | `results` (файлы результатов пишутся всегда, «выключить» их нельзя); относительный путь, включая значение по умолчанию, разрешается относительно каталога конфиг-файла |
| `logs_dir` | пусто (лог только в stdout); относительный путь разрешается относительно каталога конфиг-файла |
| `mark_rate` | 10 |
| `mark_threshold` | 5 |
| `bots_enabled` | false |
| `bot_seed` | 42 (если поле отсутствует; бот i получает seed `bot_seed + i`) |
| `bot_decision_timeout` | 5s (ограничивает один вызов стратегии встроенного бота; невалидное значение — ошибка запуска) |
| `viewer_update_interval` | 5s (периодических SSE-рассылок состояния; невалидное значение или ≤ 0 — ошибка запуска) |

Клампинг `max_players` двухслойный: загрузчик конфига заменяет
отсутствующее или ≤ 0 значение на 30 (`bot_config.go`), а движок
(`game.NewEngine`) дополнительно поднимает любое < 1 до 1 — `max_players: 1`
при этом остаётся легитимным соло-матчем. Через конфиг-файл движковый
кламп недостижим: значения ≤ 0 уже заменены на 30.

Ботами добиваются свободные слоты до `max_players` при `StartGame`
(`bots_enabled: true`); отдельный параметр количества ботов отсутствует —
оно всегда равно числу незанятых слотов. Стратегии назначаются
последовательной ротацией (aggressive, defensive, expansion, random,
simple), выбором из конфига не управляются.

Итоговая оценка (mark) считается движком (`game.Config.Mark`):
`mark = (territory + mark_rate/2) / mark_rate` (округление по rate;
при `mark_rate <= 0` — равна territory), ограниченная сверху
`mark_threshold` и снизу нулём. Оценка не отдаётся через JSON API —
она используется только при печати результатов матча.

**Env-переменные (переопределяют config.json):**

| Переменная | По умолчанию | Описание |
|------------|-------------|----------|
| `PORT` | 8080 | HTTP порт |
| `MAX_PLAYERS` | 30 | Максимум игроков |
| `MAX_TURNS` | 200 | Максимум ходов |
| `TURN_TIMEOUT_SECONDS` | 15 | Таймаут хода в секундах; если задан — переопределяет `turn_delay` из config.json |

**CLI-флаг:** `-config` — путь к JSON config file.

## 16. Интерактивная консоль

```
> start
> stop
> pause
> resume
> results
> quit
```

**Команды:**

| Команда | Описание |
|---------|----------|
| `start` | Запуск игры (аналог POST /api/v1/start) |
| `stop` | Остановка игры (аналог POST /api/v1/stop); результаты матча сохраняются |
| `pause` | Пауза (аналог POST /api/v1/pause) |
| `resume` | Возобновление (аналог POST /api/v1/resume) |
| `results` | Вывод результатов в stdout + сохранение в файл |
| `quit` | Остановка сервера; если матч идёт, его результаты сохраняются перед выходом |

**Сохранение результатов:**

Файлы: `results_dir/results.YYMMDD.HHMMSS.txt` (Go layout `060102.150405`,
локальное время) и парный `results.YYMMDD.HHMMSS.html` — автономная HTML-
копия страницы визуализации с зафиксированным состоянием матча: открывается
из файла без запущенного сервера (audit #112). Секунды в имени и счётчик
при коллизии гарантируют, что записи разных матчей не перезаписывают друг
друга.

Каталог задаётся конфигом и всегда существует: `results_dir` по умолчанию
равен `results`, относительный путь (в том числе значение по умолчанию)
разрешается относительно каталога конфиг-файла, а без конфиг-файла —
относительно каталога запуска сервера. Отключить запись файлов результатов
конфигурацией нельзя (audit #103).

Записывается один раз на матч:

- при естественном завершении игры (`GAME_OVER`);
- при любой остановке идущего матча — `stop` (консоль или `POST /api/v1/stop`)
  и `quit` (audit #104). Матч, остановленный до естественного конца, получает
  тот же файл, что и завершившийся; повторной записи для уже сохранённого
  матча не бывает;
- по команде `results` — это снимок по требованию оператора, он не заменяет
  запись об окончании матча.

Остановка на регистрации (матч ещё не начал разрешать ходы) файл не пишет.

Первые строки файла — счётчик реально разрешённых ходов и признак завершения:

```
=== Game Results ===
Turns played: 37 of 200
Game over: no
```

`Turns played` берётся из счётчика движка, который продвигается только при
разрешении хода, поэтому остановленный досрочно матч показывает фактическое
число сыгранных ходов, а не конфигурационный максимум.
