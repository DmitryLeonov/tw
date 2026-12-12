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
| **HTTP Client** | REST API (регистрация, опрос состояния) |
| **WebSocket Client** | Отправка действий, приём событий |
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
├── internal/api/client.go       # HTTP + WebSocket API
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
├── Api/GameApiClient.cs         # HTTP + WebSocket API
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
│   ├── ActionResponseTests.cs   # Ожидание результата действия, mock WS (xUnit)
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

### 6.1 Go-клиент: HTTP polling + WebSocket submit

Go-клиент использует **HTTP-опрос** для получения состояния и **WebSocket** только для отправки действий.

**Правило:** Go-клиент получает состояние только через HTTP. Из WebSocket он читает лишь ping (отвечая pong) и событие `GAME_OVER`; игровые события для принятия решений не использует.

1. `Join` → регистрация, получение токена.
2. `GetObservation` (HTTP) → начальное состояние.
3. `ConnectWebSocket` → подключение к WS.
4. Цикл:
   - `GetObservation` (HTTP) → текущее состояние.
   - `strategy.Decide(obs)` → решение.
   - `SubmitActionWebSocket(conn, msg)` → отправка через WS.
   - HTTP polling (500ms) до изменения `turn`.
5. Reconnect: при потере WS → `GetObservation` прежним токеном → проверка
   `game_over` → токен жив: `ConnectWebSocket` прежним токеном; токен
   невалиден: `Join` (re-join) → `ConnectWebSocket` (см. §13.2).
6. Game over: финальный вывод, затем ожидание следующей игры (§13.4) —
   `Run` зациклен на `playGame` → `waitForNextGame`.

### 6.2 Python-клиент: WebSocket events

Python-клиент использует **WebSocket events** для получения состояния.

**Правило:** Python-клиент читает все события из WS (ACTION_ACCEPTED, TURN_RESOLVED, OBSERVATION, GAME_OVER, ERROR, STILL_ALIVE, CONNECTED).

1. `GameApiClient.register()` → регистрация.
2. `api_client.connect()` → подключение к WS.
3. `_wait_for_observation()` → ожидание первого OBSERVATION.
4. Цикл:
   - `strategy.decide(observation)` → решение.
   - `api_client.submit_action(msg)` → отправка через WS.
   - `_wait_for_observation()` → ожидание TURN_RESOLVED + OBSERVATION.
5. Reconnect: при потере WS → `api_client.connect()` → `_wait_for_observation()`.
6. Game over: финальный вывод, затем `await self._wait_for_next_game(...)` —
   ожидание следующей игры (§13.4); `run()` зациклен на `_play_game` →
   `_wait_for_next_game`.

### 6.3 C#-клиент: HTTP polling + WebSocket submit + response queue

C#-клиент использует **HTTP-опрос** для состояния, **WebSocket** для отправки действий и **очередь сообщений** для ответа сервера.

**Правило:** C#-клиент имеет background read loop, который буферизует все WS-сообщения в `ConcurrentQueue`. `WaitForActionResponseAsync` читает из очереди, ожидая ACTION_ACCEPTED или ERROR. События сопоставляются с ожидаемым ходом: вердикт более раннего хода — остаток предыдущей итерации (очередь между ходами не опустошается), он отбрасывается; ход, ушедший вперёд относительно ожидаемого, означает молчаливое принятие действия (audit #125).

1. `JoinAsync` → регистрация.
2. `ConnectWebSocketAsync` → подключение к WS + запуск background read loop.
3. `GetObservationAsync` (HTTP) → начальное состояние.
4. Цикл:
   - `GetObservationAsync` (HTTP) → текущее состояние.
   - `strategy.Decide(observation)` → решение.
   - `SubmitActionAsync(message)` → отправка через WS.
   - `WaitForActionResponseAsync(turn)` → ожидание ACTION_ACCEPTED/ERROR из очереди
     с сопоставлением по ходу (остатки прошлых ходов отбрасываются).
   - HTTP polling (500ms) до изменения `turn`.
5. Reconnect: при потере WS → `ConnectWebSocketAsync`; отказ → HTTP-проверка
   состояния прежним токеном → `game_over=true`: финальный вывод и ожидание
   следующей игры (§13.4); матч идёт: `ConnectWebSocketAsync` прежним токеном;
   проверка не прошла: `JoinAsync` (re-join) → `ConnectWebSocketAsync` (см. §13.2).
   Порядок важен: после естественного game over сервер держит токен живым, но
   отказывает в WS-хендшейке (api-spec §11) и в join до остановки матча, поэтому
   немедленный re-join даёт фатальный вердикт и убивает клиента вместо перехода
   в ожидание (audit #182).
6. Game over: финальный вывод, затем `WaitForNextGameAsync` — ожидание
   следующей игры (§13.4); `RunAsync` зациклен на `PlayGameAsync` →
   `WaitForNextGameAsync`.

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

- Сервер отправляет `websocket.PingMessage` каждые 25 секунд.
- Go-клиент: `conn.SetPingHandler()` → `conn.WriteMessage(websocket.PongMessage, ...)`.
- Python-клиент: `websockets.connect(ping_interval=20, ping_timeout=10)`.
- C#-клиент: `ClientWebSocket` auto-responds to pings (но нужен background read loop).

**Правило:** Без pong-ответов сервер закроет соединение.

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
  `target` (§15).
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
- `Tests/GameLoopTests.cs` — игровой цикл на mock-API: завершение после
  максимального числа реконнектов при HTTP 401, pass-ход без бесконечного опроса,
  пин 2-секундного бэк-оффа реконнекта (§13.1) и проверка, что пауза реально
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
- `Tests/ActionResponseTests.cs` — `WaitForActionResponseAsync`: timeout не
  трактуется как принятое действие, ERROR из очереди, очистка очереди при
  реконнекте, `Dispose()` без зависания, когда сервер не отвечает на close
  handshake (mock WebSocket-сервер), сопоставление событий с ожидаемым ходом:
  остатки TURN_RESOLVED/OBSERVATION/ACTION_ACCEPTED прошлых ходов отбрасываются,
  ход вперёд = принятие, ERROR более позднего хода («stale turn») — реальный
  вердикт, а не таймаут (audit #125), закрытие сокета предыдущего соединения
  при реконнекте — mock-сервер считает расторгнутые TCP-соединения (audit #126).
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
  с `observation` и `results` — путь `WaitForActionResponseAsync`, `JoinResponse`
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
  adoption токена, другие 2xx — 202/204 — отказ с текстом «join failed with
  status N» (§4, audit #196), 409 с телом ошибки сервера, невалидный JSON), `401`
  в `GetObservation`, WS-dial из `websocket_url` ответа + `?token=`,
  `BuildActionMessage` (pass-конвенция).
- `internal/api/ws_write_test.go` — сериализация записей в WS под `-race`
  (ping/pong + 20k actions), guard против фантомного HTTP-submitter.
- `internal/game/loop_test.go` — fatal-строки join (§13.2) и немедленный выход
  `Run` при фатальном отказе re-join (без ретраев и бэк-оффа, audit #127), пин
  2-секундного бэк-оффа реконнекта (§13.1), наследование
  `http_timeout` при re-join, re-join через общий `api.Client` — source-hygiene
  проверка, что `connectOrReconnect` не создаёт новый клиент на попытку
  (§9/§10.3, audit #144), логирование ERROR-событий, остановка по
  `max_reconnects` (чистый выход с кодом 0 — паритет с Python/C#,
  §13.1.5/§13.1.7, audit #138), reconnect с живым токеном без re-join
  (§13.2, audit #145), отсутствие churn при паузе, §13.4 (audit #166):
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

| Клиент | Метод |
|--------|-------|
| Go | HTTP polling (`GetObservation`) |
| Python | WebSocket events (`_wait_for_observation`) |
| C# | HTTP polling (`GetObservationAsync`) |

**Правило:** Разные подходы к получению состояния — это фактическая архитектура, а не баг. Каждый клиент реализован по-своему.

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

1. Go-клиент читает из WebSocket только ping/pong и `GAME_OVER`; игровые события (`OBSERVATION`, `TURN_RESOLVED`) для логики не используются — состояние берётся из HTTP.
2. C#-клиент имеет background read loop, который буферизует все WS-сообщения в
   `ConcurrentQueue`. Между ходами очередь не опустошается полностью: в ней
   остаётся хвост хода (TURN_RESOLVED + OBSERVATION, пришедшие после вердикта),
   поэтому `WaitForActionResponseAsync` сопоставляет события с ожидаемым ходом и
   отбрасывает остатки прошлых ходов (audit #125). Очередь очищается при каждом
   реконнекте (audit #51).
3. Python-клиент использует `websockets` библиотеку с `ping_interval=20`, что отличается от серверных 25 секунд.
4. C#-клиент использует `CamelCase` для JSON-сериализации (через `JsonNamingPolicy.CamelCase`), но сервер ожидает `snake_case`. Это работает, потому что C#-клиент отправляет `ActionMessage` с `CamelCase`, а сервер парсит его без учёта регистра.
5. Go-клиент использует `gorilla/websocket`, Python — `websockets`, C# — `System.Net.WebSockets.ClientWebSocket`. Разные библиотеки, разные API.
6. C#-клиент не имеет `AggressiveStrategy` (только `SimpleStrategy`).
7. Python-клиент имеет `AggressiveStrategy`, но она не доступна в Go и C# клиентах.
8. Модели данных всех трёх клиентов намеренно не включают поля
   `expand/attack/fortify_targets` и `players[].name/energy/territory`,
   которые сервер отправляет (api-spec §4): эталонные стратегии вычисляют
   цели сами, а лишние ключи одинаково игнорируются десериализацией во всех
   трёх языках — информационного преимущества нет ни у кого. Студент может
   добавить эти поля в модель своего клиента без изменений на сервере.
9. Python-клиент использует синхронный `httpx.Client` для HTTP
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
