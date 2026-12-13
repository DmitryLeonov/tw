# Territory Wars — Правила разработки внешних клиентов

## 1. Назначение

Каталог содержит эталонные внешние клиенты Territory Wars.

Поддерживаемые языки:
- Python;
- C#;
- Go.

Клиенты запускаются на компьютерах студентов и взаимодействуют с игровым сервером через HTTP API.

Основная задача — предоставить понятную, надёжную и расширяемую основу для реализации игровых стратегий.

## 2. Общие требования

Все клиенты должны:
- использовать один и тот же серверный API;
- реализовывать одинаковый игровой протокол;
- корректно обрабатывать сетевые ошибки;
- поддерживать таймауты;
- корректно завершаться;
- иметь независимую от сетевого взаимодействия стратегию;
- работать на Windows и Linux.

Не создавать собственные игровые правила.

Не изменять серверный протокол ради удобства отдельного языка.

## 3. Структура клиентов

Каждый клиент состоит из одинаковых логических компонентов:

| Компонент | Описание |
|-----------|----------|
| **HTTP Client** | REST API: `join`, снимок состояния, `leaderboard` (§6.1) |
| **WebSocket Client** | Канал состояния (события) и отправки действий (§6.1) |
| **API Models** | Структуры данных, соответствующие контракту сервера |
| **Game Agent** | Алгоритм принятия решений (Strategy) |
| **Game Loop** | Основной цикл: observe → decide → submit → repeat |
| **Configuration** | Параметры подключения, имя игрока, таймауты |
| **Logging** | Дублирование вывода в stdout + log file |
| **Error Handling** | Сетевые ошибки, таймауты, невалидные ответы |

### 3.1 Go-клиент

```
twclients/golang/
├── cmd/client/main.go           # Точка входа
├── internal/api/client.go       # HTTP API (join / state / leaderboard)
├── internal/api/ws.go           # WebSocket: read-pump событий + отправка действий
├── internal/config/config.go    # Загрузка конфигурации
├── internal/game/loop.go        # Игровой цикл
├── internal/models/models.go    # Модели данных
├── internal/strategy/strategy.go # Интерфейс Strategy
├── internal/strategy/simple.go  # Простая стратегия
├── config.json
└── go.mod / go.sum
```

### 3.2 Python-клиент

```
twclients/python/
├── main.py                      # Точка входа
├── client/
│   ├── __init__.py
│   ├── api.py                   # HTTP + WebSocket API
│   ├── models.py                # Модели данных
│   ├── strategy.py              # IGameStrategy + стратегии
│   └── game_loop.py             # Игровой цикл
├── config.json
├── pyproject.toml
└── tests/
    ├── test_api.py
    ├── test_config.py
    ├── test_models.py
    ├── test_strategy.py
    ├── test_game_loop.py
    └── test_main_interrupt.py
```

### 3.3 C#-клиент

```
twclients/csharp/
├── Program.cs                   # Точка входа
├── TerritoryWars.Client.csproj
├── Logger.cs                    # Dual writer (Console + file)
├── Config.cs                    # Разрешение настроек (CLI > config.json/env > defaults)
├── ShutdownSignals.cs           # SIGTERM → тот же CancellationTokenSource, что Ctrl+C
├── Api/GameApiClient.cs         # HTTP API (join / state / leaderboard)
├── Api/WebSocketConnection.cs   # WebSocket: read-pump событий + отправка действий
├── Game/GameLoop.cs             # Игровой цикл
├── Models/                      # Models (Observation, Cell, Action, etc.)
├── Strategy/
│   ├── IGameStrategy.cs         # Интерфейс стратегии
│   └── SimpleStrategy.cs        # Простая стратегия
├── Tests/
│   ├── StrategyTests.cs         # Тесты стратегии (xUnit)
│   ├── ConfigTests.cs           # Тесты конфигурации (xUnit)
│   ├── JoinTests.cs             # Разбор join-ответов, фатальные ошибки (xUnit)
│   ├── GameLoopTests.cs         # Игровой цикл на mock-API (xUnit)
│   ├── WebSocketLivenessTests.cs # Живость канала состояния, mock WS (xUnit)
│   ├── WebSocketConnectionTests.cs # Дедлайн WS-handshake, адрес из join-ответа (xUnit)
│   ├── ActionSerializationTests.cs # Wire-формат ACTION (xUnit)
│   ├── ModelSerializationTests.cs # Разбор ответов сервера моделями (xUnit)
│   ├── SignalTests.cs           # Отмена по SIGTERM (xUnit)
│   ├── ProjectHygieneTests.cs   # Чистота csproj (xUnit)
│   └── TerritoryWars.Client.Tests.csproj # Тестовый проект (ProjectReference на основной)
├── config.json
├── build.sh / build.cmd         # Скрипты сборки
├── run.sh / run.cmd             # Скрипты запуска
└── README.md / README.rus.md
```

## 4. Единый контракт API

Единственным источником истины для HTTP API является серверная реализация и актуальная спецификация (`docs/api-spec.md`).

Все клиенты должны одинаково трактовать:
- JSON-поля;
- типы данных;
- координаты;
- игровые действия;
- ресурсы;
- идентификаторы;
- статусы матча;
- ошибки;
- временные метки.

Особое внимание уделять:
- отсутствующим JSON-полям;
- null;
- нулевым значениям;
- enum;
- целочисленным значениям;
- массивам;
- вложенным структурам.

Не допускать различий в трактовке одного и того же Observation.

## 5. Разделение ответственности

Каждый клиент должен разделять следующие компоненты:

1. **API Client** — HTTP-взаимодействие.
2. **Models** — игровые модели и сериализация.
3. **Strategy** — принятие решений.
4. **Game Loop** — управление игровым циклом.
5. **Configuration** — параметры запуска.
6. **Logging** — диагностика.

**Правило:** Стратегия не должна зависеть от HTTP-клиента. Сетевой код не должен содержать игровые эвристики.

## 6. Игровой цикл (Game Loop)

### 6.1 Единая схема взаимодействия

Все три клиента реализуют одну и ту же схему взаимодействия с сервером.
Отличаться может только транспортная обвязка языка (Go: read-pump + канал
событий; C#: `ClientWebSocket` + `Channel<ServerEvent>`; Python:
`await recv()`), модель ошибок и имена — не протокол.

Распределение каналов:

| Канал | Назначение |
|-------|-----------|
| WebSocket | состояние (события) и действия |
| HTTP | `join`, снимок состояния (`state`), `leaderboard` |

**Правило:** Событийный поток WebSocket — источник состояния. HTTP не
опрашивается ради получения состояния.

1. Сервер шлёт `CONNECTED` + `OBSERVATION` сразу после WS-хендшейка
   (`round_manager.Connect`) — при первом подключении и при каждом
   реконнекте, — и `TURN_RESOLVED` + `OBSERVATION` после каждого
   разрешённого хода (api-spec §11).
2. Действия отправляются по тому же WebSocket. HTTP-пути отправки действия
   у клиента нет.
3. Ход разрешено играть, когда пришёл `OBSERVATION` с номером хода больше
   уже сыгранного (`turn > not_before`). На свежем соединении принимается
   любой ход (`not_before = -1`) — сервер сам сообщает актуальный ход.
4. `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED`, `ERROR` — обычные
   события, а не сигналы хода: ход разрешается по серверным часам
   независимо от них, поэтому ни одно из них не завершает ожидание
   (audit #86). `OBSERVATION` уже сыгранного хода игнорируется.
5. Одно действие на ход: цикл не отправляет второе действие для того же
   хода — движок отклоняет его ERROR'ом `action already submitted for this
   turn` (`twserver/internal/game/engine.go`). Отметка о сыгранном ходе
   сбрасывается при каждом новом соединении: действие могло уйти вместе со
   старым сокетом, а дубль стоит только ERROR.
6. Если событийный поток молчит `EVENT_TIMEOUT` (10 с), берётся ровно один
   HTTP-срез состояния. Бюджет отсчитывается от **последнего события**: любое
   событие, включая `STILL_ALIVE`, его перезапускает — меряется молчание
   потока, а не длительность ожидания (иначе пауза с работающими heartbeat'ами
   давала бы HTTP-срез каждые 10 с, то есть тот самый опрос по таймеру).
   - срез успешен и ход новее — ожидание завершено, этот ход играется;
   - срез успешен и ход прежний — матч на паузе или ещё не начат: ждём
     дальше, без реконнекта и без повторного действия;
   - срез не удался — соединение «полутяжёлое» (живое на вид, но ничего не
     приносит): это потеря соединения, дальше работает recovery-тропа
     §13.2 (audit #198 — прежние HTTP-polling клиенты писали о неудачном
     чтении и продолжали опрашивать, оставляя клиента zombie навсегда).

   Опрос состояния по таймеру вместо этого среза запрещён.
7. Конец матча приходит двумя путями, и финальный снимок берётся оттуда, где
   он есть:
   - при естественном завершении (`turn >= max_turns`) движок выставляет
     `game_over` **до** рассылки последнего хода (`engine.go`), поэтому
     завершающий `OBSERVATION` приходит по WebSocket уже с `game_over: true` и
     финальным состоянием в `observation` — HTTP не нужен;
   - событие `GAME_OVER` полезной нагрузки не несёт (`broadcastGameOver` шлёт
     только `type` и `message`), поэтому если цикл узнаёт о конце из него (или
     из HTTP-среза/ожидания следующей игры), финальный снимок читается через
     `GET /api/v1/state`.

   Это единственные чтения состояния в штатном игровом цикле; опрос состояния
   по таймеру вместо них запрещён.
8. Game over не завершает клиента: §13.4.

Бюджет ожидания события один для всех трёх привязок — 10 с
(`defaultEventTimeout` в Go, `DefaultEventTimeout` в C#,
`EVENT_TIMEOUT_SECONDS` в Python). Бэк-офф реконнекта — 2 с (§13.1.5).
Значения запинены тестами во всех трёх клиентах.

### 6.2 Привязка Go

`internal/api/ws.go` — `WSConnection`: собственный read-pump кладёт
раскодированные `models.Event` в буферизованный канал (64, переполнение —
сброс старейшего с предупреждением), свой ping-тиккер и pong-хендлер,
дедлайн на каждое чтение (`WSPingInterval + WSPongTimeout`), `Close()`,
`Err()`. `internal/api/client.go` — только HTTP.

1. `Join` → регистрация, токен, `websocket_url`.
2. `ConnectWebSocket` → WS; первое состояние приходит из потока событий.
3. `runOnConnection` → цикл:
   - `strategy.Decide(obs)` → решение;
   - `conn.SubmitAction(msg)` → отправка через WS;
   - `awaitNextObservation(ctx, conn, notBefore)` → следующее состояние из
     потока событий, при молчании — один HTTP-срез.
4. Реконнект: `connectOrReconnect` — HTTP-проверка состояния прежним
   токеном → `game_over=true`: ожидание следующей игры (§13.4); матч идёт:
   диал прежним токеном; проверка не прошла: `Join` (re-join) → диал
   (§13.2).
5. Game over: `finalState` (HTTP-снимок) → вывод, затем `waitForNextGame`;
   `Run` зациклен на `playGame` → `waitForNextGame`.

### 6.3 Привязка Python

`client/api.py` — `GameApiClient`: HTTP (`join`/`state`/`leaderboard`) плюс
`connect()`/`receive_event()`/`submit_action()` поверх `websockets`.
Читателя-пумпа нет: событие забирает сам цикл через `await recv()`.

1. `GameApiClient.register()` → регистрация, токен, `websocket_url`.
2. `api_client.connect()` → WS.
3. `_wait_for_observation()` → первое состояние из потока событий.
4. `_play_game` → цикл:
   - `strategy.decide(observation)` → решение;
   - `api_client.submit_action(msg)` → отправка через WS;
   - `_wait_for_observation(observation.turn)` → следующее состояние, при
     молчании — один HTTP-срез.
5. Реконнект: `_recover` → `_reconnect` — HTTP-проверка прежним токеном →
   токен жив: `connect()` прежним токеном; не жив: `join()` → `connect()`
   (§13.2).
6. Game over: финальный снимок и вывод, затем `await
   self._wait_for_next_game(...)` (§13.4); `run()` зациклен на `_play_game`
   → `_wait_for_next_game`.

### 6.4 Привязка C#

`Api/WebSocketConnection.cs` — read-pump `ClientWebSocket` кладёт события в
ограниченный `Channel<ServerEvent>` (64, `DropOldest`), дедлайн на каждое
чтение через отдельный `CancellationTokenSource`, `SubmitActionAsync` под
`SemaphoreSlim`, `CloseAsync`. `Api/GameApiClient.cs` — только HTTP.

1. `JoinAsync` → регистрация, токен, `websocket_url`.
2. `ConnectWebSocketAsync` → WS; первое состояние приходит из потока событий.
3. `RunOnConnectionAsync` → цикл:
   - `strategy.Decide(observation)` → решение;
   - `conn.SubmitActionAsync(message)` → отправка через WS;
   - `AwaitNextObservationAsync(...)` → следующее состояние из потока
     событий, при молчании — один HTTP-срез.
4. Реконнект: `ConnectOrRecoverAsync` → `RejoinAndDialAsync` — HTTP-проверка
   состояния прежним токеном → `game_over=true`: ожидание следующей игры
   (§13.4); матч идёт: диал прежним токеном; проверка не прошла: `JoinAsync`
   (re-join) → диал (§13.2). Порядок важен: после естественного game over
   сервер держит токен живым, но отказывает в WS-хендшейке (api-spec §11) и
   в join до остановки матча, поэтому немедленный re-join даёт фатальный
   вердикт и убивает клиента вместо перехода в ожидание (audit #182).
5. Game over: финальный снимок и вывод, затем `WaitForNextGameAsync`;
   `RunAsync` зациклен на `PlayGameAsync` → `WaitForNextGameAsync`.


## 7. Интерфейс стратегии

Во всех реализациях должна существовать отдельная точка расширения для алгоритма принятия решений.

Логический контракт:

```text
Decide(Observation) -> Action
```

Стратегия:
- получает Observation;
- анализирует доступную информацию;
- возвращает Action;
- не выполняет HTTP-запросы;
- не изменяет Observation;
- не получает доступ к внутреннему состоянию сервера.

Базовая стратегия должна быть понятной студенту. Не перегружать учебный пример сложными паттернами проектирования.

### 7.1 Go

```go
type Strategy interface {
    Decide(observation *models.Observation) *models.Action
}
```

Реализация: `SimpleStrategy` в `internal/strategy/simple.go`.

**Правило:** `Decide` возвращает `*models.Action` или `nil` (pass).

### 7.2 Python

```python
class IGameStrategy(ABC):
    @abstractmethod
    def decide(self, observation: Observation) -> Action:
        ...
```

Реализации: `SimpleStrategy`, `AggressiveStrategy` в `client/strategy.py`.

**Правило:** `decide` возвращает `Action` (type + optional target).

### 7.3 C#

```csharp
public interface IGameStrategy
{
    TerritoryWars.Models.Action Decide(Observation observation);
}
```

Реализация: `SimpleStrategy` в `Strategy/SimpleStrategy.cs`.

**Правило:** `Decide` возвращает `Action` или `pass`.

## 8. Ограничения доступной информации

Стратегия может использовать исключительно информацию, полученную от сервера в Observation.

Запрещено:
- получать скрытые данные;
- пытаться восстановить полное состояние сервера;
- обращаться к внутренним API;
- использовать данные визуализатора;
- использовать информацию о других участниках, недоступную через Observation.

Не закладывать в эталонные стратегии нечестные преимущества.

## 9. Работа с HTTP

Все запросы должны:
- использовать таймауты;
- проверять HTTP status code;
- корректно обрабатывать ошибки;
- проверять формат ответа;
- ограничивать повторные попытки.

Повторять запросы можно только тогда, когда это безопасно с учётом семантики конкретного endpoint.

Особенно осторожно обращаться с отправкой Action: повторная отправка может привести к конфликту или дублированию действий.

**Правило:** Не создавать новый HTTP-клиент для каждого запроса. Не выводить секреты в лог.

## 10. Языковые требования

### 10.1 Python

- Поддерживать Python 3.12+.
- Использовать type hints.
- Предпочитать стандартные средства языка и минимальный набор зависимостей.
- Использовать отдельные модели данных (dataclasses / Pydantic).
- Использовать `logging` module.
- Обрабатывать сетевые ошибки и исключения.
- Корректно завершать работу при Ctrl+C.

### 10.2 C#

- Поддерживать .NET 10+.
- Использовать HttpClient.
- Применять async/await.
- Использовать CancellationToken.
- Использовать System.Text.Json.
- Не создавать HttpClient на каждый запрос.
- Корректно обрабатывать отмену и исключения.

### 10.3 Go

- Поддерживать Go 1.22+.
- Использовать net/http.
- Использовать encoding/json.
- Использовать context.Context.
- Переиспользовать http.Client.
- Проверять и закрывать HTTP response body.
- Не игнорировать ошибки.
- Соблюдать идиоматичный стиль Go.

## 11. Конфигурация

### 11.1 Go-клиент

```json
{
  "server": "http://localhost:8080",
  "player_name": "StudentBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "strategy": "simple",
  "max_retries": 10,
  "logs_dir": "logs"
}
```

CLI-флаги: `--server`, `--name`, `--config`, `--log-level`.

### 11.2 Python-клиент

```json
{
  "server": "http://localhost:8080",
  "player_name": "StudentBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "strategy": "simple",
  "max_retries": 10,
  "logs_dir": "logs"
}
```

CLI-аргументы: `--server`, `--name`, `--config`, `--log-level`.

**Значения `log_level`:** общий ключ `log_level` (Go и Python) принимает один и
тот же набор: `DEBUG, INFO, WARN, WARNING, ERROR`, где `WARN` и `WARNING` —
синонимы (уровень предупреждений). Недопустимое значение в обоих клиентах
означает одно и то же: откат на `INFO` с предупреждением в логе, а не молчаливая
подмена (audit #147). В C#-клиенте ключа `log_level` нет — его `Logger` пишет
все сообщения без фильтра по уровню.

### 11.3 C#-клиент

```json
{
  "ServerUrl": "http://localhost:8080",
  "PlayerName": "StudentBot",
  "HttpTimeoutSeconds": 10,
  "Strategy": "Simple",
  "MaxRetries": 10,
  "LogsDir": "logs"
}
```

CLI-аргументы: `--config`, `--server`, `--name`, `--strategy`.

Env-переменные: `TERRITORYWARS_*` (префикс).

### 11.4 Приоритет конфигурации

**Правило:** CLI-флаги > config.json > значения по умолчанию.

## 12. Логирование

### 12.1 Go-клиент

`multiWriter` — дублирует `slog` вывод в stdout и log file.

Log file: `logs_dir/player_name.log`.

### 12.2 Python-клиент

`logging` module — file handler + basicConfig.

Log file: `logs_dir/player_name.log`.

### 12.3 C#-клиент

`Logger` (static class) — `StreamWriter` + `Console.WriteLine`.

Log file: `logs_dir/player_name.log`.

**Правило:** Все три клиента дублируют вывод в stdout и log file. Не выводить токены в лог.

## 13. Обработка ошибок и переподключение

### 13.1 Общие принципы

1. Все три клиента поддерживают переподключение при потере WS-соединения.
2. При потере WS → проверка `game_over` через HTTP прежним токеном →
   токен жив: reconnect прежним токеном; токен невалиден: re-join (новый
   токен) → reconnect (см. §13.2).
3. `max_retries` (по умолчанию 10) — максимальное количество переподключений.
   Счётчик считает реконнекты **без продвижения хода**: он сбрасывается только
   когда номер хода вырос (Go — рост `turn`, C# — разрешение хода, Python —
   `_note_progress`). Реконнект, после которого ход остался прежним, признаком
   здоровья соединения не считается, иначе флэпающее соединение (коннект →
   разрыв до разрешения хода) делает лимит недостижимым и клиент бесконечно
   переподключается вместо выхода через ~20 с (audit #90, audit #128).
4. После re-join клиент продолжает игру с новым токеном.
5. **Бэк-офф:** все три клиента выдерживают одинаковую паузу 2 с между
   неудачными попытками переподключения (`reconnectDelay` в Go,
   `DefaultReconnectDelay` в C#, `RECONNECT_DELAY_SECONDS` в Python).
   Пауза начисляется **за каждую неудачную попытку**, а не только за
   неудачный re-join: цепочка «dial → проверка состояния → re-join» считается
   одной попыткой, и после её провала пауза обязательна независимо от того,
   на каком шаге цепочки произошла ошибка и успешным ли оказалось само
   восстановление (иначе сервер, который принимает WS-хендшей, но продолжает
   отказывать в остальном, сжигает бюджет `max_retries` за миллисекунды —
   audit #140).
   С `max_retries=10` клиент завершается через ~20 с после **исчезновения
   процесса сервера** (сетевые ошибки/отказ соединения) — ни один клиент не
   «доживает» до следующего запуска сервера (audit #102). Значения запинены
   тестами во всех трёх клиентах. Пока сервер отвечает, бюджет не тратится:
   ожидание следующей игры (§13.4) не ограничено. Исчерпание бюджета
   реконнектов — штатное завершение: код выхода 0 во всех трёх клиентах,
   как и при Ctrl+C (§13.1.7; audit #138 — Go возвращал ошибку и выходил с 1).
6. Ресурсы прежнего соединения освобождаются до создания нового: C#-клиент
   делает `Abort()` + `Dispose()` предыдущего `ClientWebSocket` в
   `ConnectWebSocketAsync`, иначе каждый реконнект оставляет незакрытый
   TCP-дескриптор до финализатора GC (audit #126).
7. **Коды выхода:** SIGINT/SIGTERM (Ctrl+C) — штатный способ остановить
   клиента, поэтому он даёт код выхода 0 («Interrupted by user» в Python,
   `run(ctx) int` с `errors.Is(err, context.Canceled)` в Go,
   `Console.CancelKeyPress` + `PosixSignalRegistration` для SIGTERM в C#).
   Реальная ошибка цикла/конфигурации — код 1. Разных кодов выхода при
   одинаковом сценарии в трёх клиентах быть не должно (audit #129,
   audit #139 — SIGTERM).
8. **Дедлайн WS-handshake:** установка соединения ограничена тем же
   `http_timeout`, что и HTTP-запросы (Go — `websocket.Dialer.HandshakeTimeout`,
   C# — `CancelAfter(http_timeout)` на отдельном токене вокруг
   `ClientWebSocket.ConnectAsync`, Python — `open_timeout` в `websockets`;
   раньше там оставался библиотечный дефолт 10 с, и клиент с `http_timeout: 30`
   сдавался на handshake через 10 с, а с `http_timeout: 3` ждал 10 — audit #185).
   Сервер, принявший TCP и не завершивший upgrade, не должен вешать клиента
   навсегда: отказ — обычная ошибка dial, она проходит через ветку
   восстановления и бэк-офф (§13.1.5), а не завершает клиента (audit #141).
   В C# отказ оформляется как `TimeoutException`, а не
   `OperationCanceledException`: последний означает «приложение останавливается».

### 13.2 Re-join

При `StopGame` сервер инвалидирует все токены. Во время матча сервер держит
отключённого игрока зарегистрированным с его прежним токеном
(twserver/AGENTS §15), поэтому re-join условный. Клиент должен:

1. Заметить ошибку WS.
2. Проверить состояние через HTTP прежним токеном.
3. Проверка прошла (токен жив) → переподключиться к WS с прежним токеном.
4. Проверка не прошла (токен инвалидирован) → `Join` с новым токеном
   и переподключение с ним.

**Правило:** Все три клиента реализуют условный re-join. Безусловный re-join
с живым токеном получает от сервера `player name "..." already registered` —
фатальную ошибку по §13.2 — и убивает клиента после первого же восстановимого
разрыва (audit #47, audit #145). Фактические строки ошибок
`Join` от сервера: `match is full`, `player name "..." already registered
as ...`, `game already started — new players can join only before the
start` (см. api-spec §3). Строка `game stopped — restart to play again`
по HTTP недостижима (guard сервера перед `Join` отвечает `game already
started` — audit #155), строка `registration is closed` — legacy; обе
клиенты матчат защитно, для совместимости со старыми версиями сервера
(Go и C# — обе, Python — только `game stopped`). Совпадение с
любой из этих строк — fatal, клиент выходит gracefully; сетевые ошибки
и таймауты — не fatal, re-join повторяется. Fatal-вердикт должен
останавливать весь игровой цикл, а не только текущую попытку re-join:
иначе ретраи с бэк-оффом повторяют условие, которое сервер не снимет
(audit #127 — в Go-клиенте ошибка терялась в общем счётчике реконнектов).

### 13.3 WebSocket ping/pong

Сервер отправляет `websocket.PingMessage` каждые 25 секунд и ждёт pong 120
секунд (`wsPingPeriod`/`wsPongWait`). Клиенты не полагаются только на этот
пульс: каждый сам держит соединение и сам замечает мёртвого пира, одними и
теми же числами (audit #198):

| Параметр | Go (`internal/api/ws.go`) | C# (`Api/WebSocketConnection.cs`) | Python (`client/api.py`) |
|----------|---------------------------|-----------------------------------|--------------------------|
| ping клиента | `WSPingInterval` = 20 с (свой тиккер) | `KeepAliveInterval` = 20 с | `ping_interval=20` |
| бюджет pong | `WSPongTimeout` = 10 с | `KeepAliveInterval` + дедлайн чтения | `ping_timeout=10` |
| дедлайн чтения сокета | `WSPingInterval + WSPongTimeout` = 30 с на каждый `ReadMessage` | `CancelAfter` на каждый `ReceiveAsync` | следует из `ping_timeout`: отсутствие pong валит `recv()` |

- Go отвечает pong через `SetPingHandler`, Go и C# читают события в
  отдельном read-pump, поэтому ping/pong и дедлайн чтения работают, пока
  игровой цикл занят стратегией или HTTP-вызовом.
- В Python читателя-пумпа нет: `websockets` сама шлёт ping и валит `recv()`
  при пропущенном pong, а синхронный HTTP-вызов (`§19.6`) на время
  перекрывает событийный цикл — после возврата `recv()` получает ошибку
  соединения и цикл идёт в §13.2.

**Правило:** Без pong-ответов сервер закроет соединение. Числа keepalive
одинаковы во всех трёх привязках и запинены тестами
(`TestKeepaliveBudgetParity`, `KeepaliveAndEventBudgets_AreIdenticalInAllThreeBindings`,
`TestKeepaliveParity`): полутяжёлое соединение — TCP жив, кадров нет —
обязано быть замечено клиентом, а не пережидаться опросом состояния.

### 13.4 Ожидание следующей игры (game over — не выход)

Game over **не завершает клиента** (audit #166). Все три клиента при
окончании матча — независимо от того, как он обнаружен (WS-событие
`GAME_OVER`, `game_over=true` в HTTP-состоянии или вердикт действия) —
печатают финальное состояние/лидерборд и переходят в состояние ожидания
следующей игры, а не выходят:

1. Опрос HTTP-состояния каждые `reconnectDelay` (2 с).
2. Сервер отвечает `game_over=true` — матч ещё не перезапущен: ждать
   дальше, бюджет реконнектов не тратится (ожидание не ограничено).
3. Проверка состояния не проходит (StopGame инвалидировал токены,
   twserver/AGENTS §15) → re-join по §13.2 → переподключение WS → игра
   продолжается с новым токеном.
4. Фатальный отказ `join` (§13.2) — graceful exit.
5. Неудачные попытки (исчезновение процесса сервера) тратят бюджет
   `max_retries` с бэк-оффом 2 с → штатный выход с кодом 0 через ~20 с
   (§13.1.5).

**Правило:** Ветка детекции game over и recovery-тропа (§13.2) обязаны
приводить в одно и то же состояние ожидания: клиент, переживший разрыв
токенов, но увидевший game over раньше, не должен вести себя иначе.
Бюджет реконнектов — на игру: новая игра начинается со свежим бюджетом.
Раньше (до audit #166) явная ветка game over во всех трёх клиентах
завершала процесс, и перенос между играми случался только случайно —
через §13.2, когда StopGame инвалидировал токены раньше, чем клиент
успевал опросить `game_over=true`.

## 14. Тестирование

Каждая реализация должна иметь собственные unit-тесты.

Обязательно тестировать:
- JSON-десериализацию;
- JSON-сериализацию;
- выбор действий;
- граничные условия;
- отсутствие ресурсов;
- некорректные Observation;
- сетевые ошибки;
- таймауты;
- завершение игрового цикла.

Для HTTP-тестов использовать локальные mock-серверы или эквивалентные средства соответствующего языка. Не использовать работающий production-сервер для unit-тестов.

### 14.1 Python

```bash
cd twclients/python && uv run pytest tests/ -v
```

Тесты:
- `test_api.py` — URL construction (http→ws, https→wss, trailing slash, port),
  WS-адрес из поля `websocket_url` join-ответа и его обновление при re-join
  (§15, audit #142), маскирование токена в логе handshake (§12, audit #46),
  набор успешных кодов `join` — ровно 200/201, другие 2xx считаются ошибкой
  (§4, audit #196), `open_timeout` WS-handshake следует за `http_timeout`
  (§13.1.8, audit #185), сериализация Action/Observation и `pass` без ключа
  `target` (§15), keepalive-паритет привязки (`ping_interval=20`,
  `ping_timeout=10`, §13.3), общий бюджет ожидания события —
  `EVENT_TIMEOUT_SECONDS` = 10 с и он же default у `receive_event` (§6.1),
  `submit_action` пишет в WebSocket и не делает ни одного HTTP-запроса —
  у действия один канал отправки (§6.1).
- `test_config.py` — разрешение настроек (§11.4): отсутствующий config-файл не
  ошибка, а предупреждение и значения по умолчанию (паритет с Go
  `DefaultConfig()` и C# `optional: true`, audit #187), приоритет флагов над
  файлом, чтение существующего файла.
- `test_models.py` — serialization/deserialization (Point, Cell, PublicPlayer, Observation, Action, ActionMessage, JoinResponse, Event).
- `test_strategy.py` — SimpleStrategy (empty cells, attack, expand, fortify, pass, defensive fallback).
- `test_main_interrupt.py` — коды выхода `main()` при Ctrl+C и SIGTERM
  (§13.1.7, audit #137, audit #139).
- `test_game_loop.py` — игровой цикл на mock-API: reconnect с re-join под новым
  токеном, фатальная ошибка `join` («game stopped») и §13.4: выживание после
  game over (re-join после инвалидации токенов и вторая игра), ожидание при
  `game_over=true`, пока сервер отвечает, остановка при фатальном `join` и при
  исчерпании бюджета реконнектов во время ожидания (исчезновение сервера,
  audit #166), нетипичная (не fatal) ошибка `join` при re-join — не бросок, а возврат
  sentinel `DISCONNECTED`: попытка засчитывается, ретрай идёт через общий бюджет
  реконнектов (§13.1, audit #88), потеря соединения при ожидании OBSERVATION,
  обновление токена в API-клиенте, 2-секундный бэк-офф между ретраями
  `_recover` (§13.1), флэпающее соединение без продвижения хода останавливается
  по `max_reconnects`, а продвижение хода пополняет бюджет реконнектов
  (§13.1, audit #128), настройка логирования (stdout + файл), общий набор
  значений `log_level` (`WARN` = `WARNING`) и откат на `INFO` с предупреждением
  для неизвестного значения (§11, audit #147), финальный отчёт матча и
  лидерборд попадают в записи логгера, а не в `print()` (§12, audit #197).
  Единая схема взаимодействия (§6.1): бюджет ожидания события один — 10 с,
  состояние читается только из потока событий (HTTP-срез во время матча не
  вызывается), `STILL_ALIVE`/`ACTION_ACCEPTED`/`TURN_RESOLVED`/`ERROR` и
  `OBSERVATION` уже сыгранного хода не продвигают ход, при молчании потока
  берётся ровно один HTTP-срез, а поток heartbeat'ов перезапускает бюджет
  ожидания и не даёт срезу сработать вовсе (`test_event_budget_is_per_silence_not_per_wait`),
  неизменный срез не даёт отправить второе
  действие для того же хода, а неудачный срез — это потеря соединения с
  переходом в §13.2 (sentinel `DISCONNECTED`), финальный снимок после
  `GAME_OVER` читается через HTTP (audit #198).

### 14.2 C#

Тесты в отдельном xUnit-проекте `Tests/TerritoryWars.Client.Tests.csproj`
(xunit + Microsoft.NET.Test.Sdk, `ProjectReference` на основной проект;
сам основной проект исключает `Tests/**` из своей компиляции):
- `Tests/StrategyTests.cs` — Decide возвращает допустимый тип действия, пустые клетки, attack/expand/fortify/pass, оборонительный режим, ограничения по энергии.
- `Tests/ConfigTests.cs` — `ConfigLoader`: значения по умолчанию, чтение config.json,
  отсутствующий JSON-файл → значения по умолчанию (источник регистрируется с
  `optional: true`, тот же фолбэк, что у Go и Python, §11.4, audit #187),
  переопределение CLI-аргументами, env-префикс `TERRITORYWARS_`, некорректные и
  неположительные числа → defaults, путь лог-файла от имени игрока.
- `Tests/JoinTests.cs` — разбор join-ответов (200 и 201 → player+token, другие
  2xx — 202/204/206 — отказ, 409 с телом ошибки сервера, невалидный JSON),
  классификация фатальных ошибок join
  («game stopped», «already registered»).
- `Tests/GameLoopTests.cs` — игровой цикл на mock-API (§6.1): состояние
  приходит только из потока WS-событий (mock-HTTP отдаёт ход 99 и считает
  обращения — во время матча состояние не читается), `STILL_ALIVE` /
  `ACTION_ACCEPTED` / `TURN_RESOLVED` / `ERROR` и `OBSERVATION` уже сыгранного
  хода не продвигают ход, при молчании потока берётся ровно один HTTP-срез и
  играется именно тот ход, а поток heartbeat'ов перезапускает бюджет ожидания и
  не даёт срезу сработать вовсе (`RunAsync_EventBudgetRestartsOnEveryEvent`),
  а молчание паузы (срез с тем же ходом) не приводит
  ни к реконнекту, ни ко второму действию за тот же ход, неудачный срез —
  потеря соединения с восстановлением по §13.2 без re-join при живом токене,
  финальный снимок после `GAME_OVER` читается через HTTP; завершение после
  максимального числа реконнектов при HTTP 401, пин 2-секундного бэк-оффа
  реконнекта (§13.1) и проверка, что пауза реально
  выдерживается между попытками — в том числе когда само восстановление
  (WS-хендшей + состояние) успешно, а цикл падает снова: mock обслуживает
  upgrade, стратегия бросает исключение, счётчик handshakes подтверждает, что
  ветка восстановления проходила не один раз (§13.1.5, audit #140);
  §13.4 (audit #166): выживание после game over — re-join после 401 и вторая
  игра (mock считает join-ы и WS-кадры второй игры), ожидание следующей игры
  при `game_over=true` с опросом состояния и финальным лидербордом, остановка
  при фатальном `join` и при исчерпании бюджета реконнектов во время ожидания;
  game over, найденный в ветке восстановления (WS-хендшей отказан 409 после
  естественного конца матча) — то же состояние ожидания без re-join, `join`
  не вызывается вовсе (§13.2/§13.4, audit #182).
- `Tests/WebSocketLivenessTests.cs` — живость канала состояния (§13.3,
  audit #198): keepalive-числа и бюджет события совпадают с Go и Python;
  молчаливый пир превращается дедлайном чтения в ошибку соединения (иначе
  полутяжёлое соединение — TCP жив, кадров нет — не замечается никогда);
  heartbeat пира держит соединение живым дольше дедлайна чтения; read-pump декодирует
  числа теми же опциями, что и отправка (без `WireOptions` `turn`/`score`
  читались нулём и цикл видел ход 0 вечно); переполнение буфера событий
  сбрасывает старейшие и не рвёт соединение; реконнект закрывает сокет
  предыдущего соединения — mock-сервер считает расторгнутые TCP-соединения
  (audit #126); `Dispose()` без зависания, когда сервер не отвечает на close
  handshake; `CloseAsync` останавливает канал и отказывает в отправке
  действий; source-hygiene: у `GameApiClient` нет submitter'а действий,
  очереди сообщений и усвоения токена из ответа — у действия один канал (§6.1).
- `Tests/WebSocketConnectionTests.cs` — установка WS-соединения: handshake
  ограничен `http_timeout` (mock принимает TCP и не отвечает на upgrade —
  клиент обязан отказать ошибкой dial, а не зависнуть навсегда, §13.1.8,
  audit #141); dial идёт по пути из `websocket_url` join-ответа (mock
  считает, какой путь запросили), пустое значение → откат на `/ws` (§15,
  audit #142).
- `Tests/ActionSerializationTests.cs` — wire-формат `ACTION`: `pass` без ключа
  `target`, целевое действие с `"target":{"x":…,"y":…}` — паритет с
  `omitempty` в Go и опущенным ключом в Python (§15, audit #143).
- `Tests/ModelSerializationTests.cs` — разбор ответов сервера моделями (§4):
  `Observation` целиком в wire-форме `twserver/internal/game/types.go`
  (snake_case-ключи, `cells[]` с `owner`/`health`/`type`, `players[]` с
  `player_id`/`score`/`connected`/`eliminated`), `Cell` без ключа `owner`
  (Go `omitempty`) → `""` вместо null, `game_over: true` — условие остановки
  цикла, `ServerEvent` без ключа `turn` → ход 0 (api-spec §11, audit #118), событие
  с `observation` и `results` — формат OBSERVATION, который читает read-pump,
  `JoinResponse`
  (§3), round-trip `ActionMessage` опциями отправки и чтения (§15, audit #186).
- `Tests/ProjectHygieneTests.cs` — в csproj клиента нет неиспользуемого
  пакета `Microsoft.Extensions.Logging.*` (логирование — собственный
  `Logger.cs`, audit #130).
- `Tests/SignalTests.cs` — SIGTERM отменяет `CancellationTokenSource`
  вместо убийства процесса дефолтной диспозицией (143) — штатный стоп с
  кодом 0 (§13.1.7, audit #139).

```bash
cd twclients/csharp && dotnet build && dotnet test Tests/
cd twclients/csharp && dotnet run -- --config config.json
```

### 14.3 Go

Тесты Go-клиента:
- `cmd/client/main_test.go` — коды выхода `run(ctx, args)`: 0 при отмене
  контекста (Ctrl+C — штатная остановка, паритет с Python/C#, audit #129),
  1 при отказе join, неизвестной стратегии и битом config.json (mock-сервер);
  паритет уровней `setupLogger` — общий набор `DEBUG, INFO, WARN, WARNING,
  ERROR` и откат на `INFO` с предупреждением для неизвестного значения
  (§11, audit #147); отсутствующий config.json — клиент работает на значениях
  по умолчанию и сообщает о ненайденном файле (§11.4, audit #187).
- `internal/config/config_test.go` — загрузка конфигурации (значения по
  умолчанию, разбор `http_timeout`/`max_retries`, подмена ненулевых значений).
- `internal/strategy/simple_test.go` — стратегия `SimpleStrategy`
  (приоритеты attack/expand/fortify/pass, выбор первой найденной цели атаки
  — паритет с серверным `simpleBot` и Python/C# (§18.3, audit #184),
  пороги энергии, оборонительная ветка, тороидальная смежность,
  пустое владение).
- `internal/models/models_test.go` — JSON-контракт моделей против сервера
  (snake_case-ключи, round-trip Observation/Action/ActionMessage/
  JoinResponse/Event/Result, omitempty: `owner`, `target`, `reason`,
  опциональные поля Event; толерантность к `expand/attack/fortify_targets`).
- `internal/api/client_test.go` — join-хендшейк (200 и 201 → player/token/ws_url,
  другие 2xx — 202/204 — отказ с текстом «join failed with
  status N» (§4, audit #196), 409 с телом ошибки сервера, невалидный JSON), `401`
  и тело ошибки 5xx в `GetObservation`, WS-dial из `websocket_url` ответа +
  `?token=`, `BuildActionMessage` (pass-конвенция).
- `internal/api/ws_write_test.go` — сериализация записей в WS под `-race`
  (ping/pong + 20k actions), guard против фантомного HTTP-submitter
  (`source-hygiene`: у `api.Client` нет пути отправки действия),
  `SubmitAction` не читает состояние (§6.1).
- `internal/api/ws_liveness_test.go` — живость канала состояния (§13.3,
  audit #198): keepalive-числа (`WSPingInterval` 20 с, `WSPongTimeout` 10 с,
  дедлайн чтения 30 с) и бюджет события 10 с совпадают с Python и C#;
  молчаливый пир обнаруживается дедлайном чтения и превращается в ошибку
  соединения — полутяжёлое соединение (TCP жив, кадров нет) не превращает
  клиента в zombie; собственный ping держит соединение живым дольше дедлайна;
  переполнение буфера событий (64) сбрасывает старейшие и не рвёт соединение —
  сервер закрывает свой канал при переполнении, поэтому читатель обязан
  работать постоянно.
- `internal/game/loop_test.go` — fatal-строки join (§13.2) и немедленный выход
  `Run` при фатальном отказе re-join (без ретраев и бэк-оффа, audit #127), пин
  2-секундного бэк-оффа реконнекта и пин бюджета ожидания события (§13.1/§6.1), наследование
  `http_timeout` при re-join, re-join через общий `api.Client` — source-hygiene
  проверка, что `connectOrReconnect` не создаёт новый клиент на попытку
  (§9/§10.3, audit #144), логирование ERROR-событий, остановка по
  `max_reconnects` (чистый выход с кодом 0 — паритет с Python/C#,
  §13.1.5/§13.1.7, audit #138), reconnect с живым токеном без re-join
  (§13.2, audit #145), единая схема взаимодействия (§6.1): состояние только из
  потока событий (HTTP-срез во время матча не вызывается), не-`OBSERVATION`
  события и `OBSERVATION` уже сыгранного хода не продвигают ход, при молчании
  — ровно один HTTP-срез, а поток heartbeat'ов перезапускает бюджет ожидания и
  не даёт срезу сработать вовсе (`TestEventBudgetRestartsOnEveryEvent`),
  неудачный срез → реконнект без re-join при живом
  токене, истечение окна событий при паузе матча не рвёт соединение, финальный
  снимок матча читается через HTTP; §13.4 (audit #166):
  выживание при game over — GAME_OVER из WS, game_over через HTTP-state и
  уже завершённый матч не завершают `Run`, а переводят его в ожидание
  следующей игры (re-join после инвалидации токенов и вторая игра),
  остановка по бюджету реконнектов во время ожидания; game over, обнаруженный
  HTTP-проверкой внутри `connectOrReconnect` (отказ WS-handshake после
  естественного конца матча), — то же состояние ожидания, а не ошибка
  реконнекта: бюджет не тратится, `join` не вызывается (§13.2/§13.4,
  audit #183).

```bash
cd twclients/golang && go test ./...
```

**Правило:** Любое изменение стратегии должно сопровождаться тестами.

## 15. Согласованность реализаций

Python, C# и Go клиенты должны иметь одинаковую функциональность.

При изменении моделей:
1. Проверить серверный контракт.
2. Обновить модели всех языков.
3. Проверить сериализацию.
4. Обновить тесты.
5. Проверить интеграционную совместимость.

По возможности использовать общие JSON test fixtures для проверки всех трёх реализаций.

**Endpoint WebSocket:** путь для WS-handshake берётся из поля `websocket_url`
join-ответа (api-spec §3), а не из захардкоженного `/ws`: Go сохраняет его в
`c.wsURL` при `Join`, Python — в `self.websocket_url`, C# — в `_wsPath`
(конструктор, куда Program.cs передаёт значение из join-ответа, и `JoinAsync`
при re-join). Пустое значение даёт откат на `/ws`. Игнорирование поля делает
модель мёртвой и ломает клиента при другом endpoint сервера (audit #142).

**Поле `target` в действии:** для `pass` ключ `target` на провод не
отправляется — Go использует `*Point` + `omitempty`, Python опускает ключ при
`target=None`, в C# `Target` — `Point?` с
`JsonIgnore(Condition = WhenWritingNull)`. Нулевая координата `{x:0,y:0}`
вместо отсутствия поля — расхождение протокола, даже если сервер обрабатывает
`pass` до валидации цели (audit #143).

## 16. Учебная направленность

Код предназначен для изучения студентами.

Поэтому:
- сохранять простую структуру;
- давать понятные имена;
- комментировать нетривиальную логику;
- избегать избыточных абстракций;
- отделять обязательный инфраструктурный код от алгоритма;
- документировать точки расширения.

Студент должен иметь возможность заменить стратегию без изменения API Client и Game Loop.

## 17. Кроссплатформенный запуск

### 17.1 Общие скрипты

- `run.sh` / `run.cmd` — запуск сервера + ботов + всех клиентов.
- `--no-go` / `--no-python` / `--no-csharp` — пропуск конкретных клиентов.
- `--no-bots` — сервер без ботов.
- `--force-start` — старт игры после регистрации.
- `--no-browser` — не открывать вьюер (`http://localhost:8080`) в браузере
  по умолчанию после готовности сервера.

**Правило:** Сбой сборки C# или отсутствие опубликованной DLL отключает
запуск C#-клиентов (`RUN_CSHARP=false`): сборка выполняется с видимым
выводом, устаревший или отсутствующий образ не запускается ни при каких
условиях (audit #169).

**Правило (audit #131/#164):** Лаунчеры — дев-удобство, а не
эксплуатационный путь. Эксплуатационный запуск сервера и клиентов —
прямые команды сборки/запуска из README. Лаунчеры не получают новых
игровых механизмов; между `run.sh` и `run.cmd` поддерживается паритет
команд, флагов и поведения запуска.

**Правило (audit #193):** Набор флагов лаунчера объявляется в его Usage-шапке,
и `run.sh`, и `run.cmd` объявляют и разбирают один и тот же набор; неизвестный
флаг — ошибка с подсказкой Usage, а не тихий пропуск. Полный набор флагов
самого клиента в лаунчер не добавляется: он описан в README и запускается
напрямую.

**Правило (audit #194):** Паритет поведения запуска закреплён тестами
`launcher_flags_test.go` и `launcher_parity_test.go`: совпадают наборы флагов,
бюджет ожидания готовности сервера, таймауты `curl` по каждому эндпоинту,
pretty-print пунктов меню (`state`/`leaderboard`) и наличие проверки того, что
сервер пережил запуск. В `run.cmd` такая проверка выполняется через
`tasklist /FI "IMAGENAME eq twserver.exe"`: у cmd нет PID процесса, запущенного
через `start`/`wt`.

### 17.2 Windows (run.cmd)

Если установлен Windows Terminal (`wt`), `run.cmd` перезапускает себя в новом
окне `wt` (`-w new`), а сервер и клиенты открываются в фоновых вкладках этого
же окна (`wt -w 0 new-tab ...`). Без `wt` каждый процесс запускается через
`start "Name" /I cmd.exe /c "cd /d dir && command"` в отдельном окне консоли.

**Правило:** Все три клиента используют одинаковый паттерн запуска на Windows.

**Правило (audit #168):** В wt-режиме вкладка сервера создаётся сразу
после консольной вкладки (tab 0) и активируется `focus-tab -t 1` после
старта: оператор видит консоль сервера (промпт game over, приглашение
`> `) без переключения вкладок. Сервер работает в собственной вкладке с
интерактивным stdin — матч после game over останавливается нажатием
Enter именно в ней (решение пользователя).

### 17.3 Linux/macOS (run.sh)

Клиенты запускаются по паттерну build-then-execute, а не через
`go run` / `dotnet run`:

- Go: сборка `go build -o bin/twclient ./cmd/client`, запуск
  `./bin/twclient --name Name --config config.json`.
- Python: интерпретируемый запуск `uv run python main.py --name Name --config config.json`.
- C#: публикация `dotnet publish -c Release`, запуск
  `dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name Name --config config.json`.

Индивидуальные `run.sh` клиентов следуют тому же паттерну: Go-клиент
запускает заранее собранный `./bin/twclient` (сборка — `build.sh`), C#-клиент —
опубликованный DLL (сборка `build.sh` = `dotnet publish`), Python-клиент —
`uv run python main.py`. Корневой `run.sh` сам выполняет сборки перед
запуском клиентов.

**Принятые ограничения запуска (решения пользователя):**

- `run.sh` стартует сервер через `nohup` без перенаправления stdin:
  консольный цикл сервера делит терминал с меню-циклом скрипта, вывод
  сервера при этом не виден (`>/dev/null`), Enter может уйти сканеру
  сервера вместо команды меню (audit #168 — оставлено осознанно;
  в run.cmd серверу соответствует отдельная вкладка).
- Меню лаунчеров и `--force-start` обращаются к захардкоженному
  `localhost:8080`, не читая `port` из config.json (audit #134):
  при другом порте меню и автостарт не работают, сам запуск — да.

## 18. Расхождения между клиентами

### 18.1 Получение состояния

Состояние во всех трёх клиентах получается одним и тем же способом — из
потока событий WebSocket; HTTP участвует только как recovery-срез при молчании
потока, как финальный снимок, если о конце матча сообщило событие `GAME_OVER`
без полезной нагрузки (§6.1, п. 7), и при ожидании следующей игры.

| Клиент | Транспорт событий |
|--------|-------------------|
| Go | read-pump → буферизованный канал `models.Event` (`internal/api/ws.go`) |
| Python | `await recv()` прямо из игрового цикла (`client/api.py`) |
| C# | read-pump → ограниченный `Channel<ServerEvent>` (`Api/WebSocketConnection.cs`) |

**Правило:** Расхождений в канале состояния между клиентами быть не должно.
Отличаться могут только транспортная обвязка языка и модель ошибок — не
протокол и не схема принятия решений.

Раньше этот раздел фиксировал обратное: Go и C# получали состояние HTTP-опросом,
Python — событиями WebSocket, и это называлось «фактической архитектурой, а не
багом». Следствием были три разных игровых цикла и три разные версии одной
проблемы: recovery-тропа (§13.2), живость соединения (§13.3) и ожидание
следующей игры (§13.4) чинились по три раза, а полутяжёлое соединение у
HTTP-polling клиентов не обнаруживалось вовсе (audit #198). После перевода всех
трёх привязок на единую схему (§6.1) расхождения в этом разделе нет.

### 18.2 Стратегии

| Клиент | Доступные стратегии |
|--------|---------------------|
| Go | `simple` (единственная) |
| Python | `simple`, `aggressive` |
| C# | `Simple` (единственная) |

**Примечание:** Python имеет `AggressiveStrategy`, но Go и C# — только `SimpleStrategy`.

### 18.3 Приоритет действий в SimpleStrategy

Эталонная SimpleStrategy идентична серверному `simpleBot` и всем трём
клиентам. Решение делится на две ветки по здоровью слабейшей своей клетки:

| Ветка | Условие | Приоритет |
|-------|---------|-----------|
| Защитная | `health` слабейшей своей клетки ≤ 3 | fortify (энергия ≥ 2) → expand (энергия ≥ 1) → pass |
| Обычная | слабейшая клетка > 3 | attack (энергия ≥ 2) → expand (энергия ≥ 1) → fortify слабейшей клетки (энергия ≥ 2) → pass |

**Правило:** Все три клиента и серверный `simpleBot` реализуют обе ветки
одинаково («comparable scores»). Цель атаки — **первая найденная** сканом
смежных клеток (серверный `simpleBot` берёт `AttackTargets[0]` — «always
picks the first available target», Python и C# возвращают первого найденного
соседа-врага); выбор «сабогого» врага — расхождение стратегии (audit #184 —
в Go-клиенте). Fortify в обычной ветке укрепляет слабейшую клетку без
дополнительного порога по здоровью. Клиент не должен отправлять действие,
стоимость которого превышает текущую энергию, — сервер отклонит такое
действие (ERROR), и ход будет потерян.

## 19. Известные ограничения

1. C#-клиент применяет `JsonNamingPolicy.CamelCase` (`WireOptions`) и к
   сериализации, и к десериализации, а сервер говорит в `snake_case`. Это
   безопасно, потому что все ключи, которые клиент отправляет, односложные
   (`type`, `turn`, `actions`, `target`, `x`, `y`), а все многословные ключи
   сервера закреплены в моделях явным `[JsonPropertyName]`
   (`match_id`, `player_id`, `game_over`, `available_actions`,
   `websocket_url`, `eliminated`, `reason`). Опции отправки и чтения одни и те
   же: разные опции на чтение молча обнуляли бы `turn`/`score`/`energy`
   (audit #186, пин `ReadPump_DecodesNumbersWithTheWireOptions`).
2. Go-клиент использует `gorilla/websocket`, Python — `websockets`, C# —
   `System.Net.WebSockets.ClientWebSocket`. Разные библиотеки, разные API,
   поэтому транспортная обвязка §6.1 в них выглядит по-разному: Go и C#
   читают события в отдельном read-pump через буфер на 64 события
   (переполнение — сброс старейшего с предупреждением), Python забирает
   событие из сокета прямо в цикле, буфера нет. Смысл один: читатель должен
   работать постоянно, потому что сервер закрывает исходящий канал игрока при
   его переполнении.
3. C#-клиент не имеет `AggressiveStrategy` (только `SimpleStrategy`).
4. Python-клиент имеет `AggressiveStrategy`, но она не доступна в Go и C# клиентах.
5. Модели данных всех трёх клиентов намеренно не включают поля
   `expand/attack/fortify_targets` и `players[].name/energy/territory`,
   которые сервер отправляет (api-spec §4): эталонные стратегии вычисляют
   цели сами, а лишние ключи одинаково игнорируются десериализацией во всех
   трёх языках — информационного преимущества нет ни у кого. Студент может
   добавить эти поля в модель своего клиента без изменений на сервере.
6. Python-клиент использует синхронный `httpx.Client` для HTTP
   (`client/api.py`): активный HTTP-вызов блокирует событийный цикл
   `asyncio` до ответа или таймаута — в это время не обрабатываются
   WS-фреймы и pong-ответы. Штатный игровой цикл последовательный, поэтому
   риск проявляется только при медленном сервере/реконнекте; перевод на
   `httpx.AsyncClient` менял бы сигнатуры API и все тесты.

## 20. Завершение работы

После изменения клиента:
- выполнить форматирование;
- выполнить unit-тесты;
- проверить сборку;
- проверить запуск;
- обновить README при необходимости.

При изменении общего контракта обязательно проверить все три языка.

В итоговом отчёте указывать реальные результаты проверок.
