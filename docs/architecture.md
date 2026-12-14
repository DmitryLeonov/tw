# Territory Wars — Архитектура системы

## 1. Обзор

Territory Wars — многопользовательская пошаговая игра за контроль территории на торической сетке 40×40. Сервер написан на Go; внешние клиенты доступны на Python, C# и Go. Студенты разрабатывают AI-стратегии для конкуренции друг с другом и встроенными ботами.

## 2. Структура проекта

```
tw/
├── AGENTS.md                    # Общие правила разработки
├── README.md / README.rus.md    # Описание проекта, команды сборки и запуска
├── run.sh / run.cmd             # Скрипты запуска (сервер + боты + клиенты)
├── docs/                        # api-spec.md, architecture.md, history.md
├── twserver/                    # Go-сервер
│   ├── AGENTS.md                # Правила серверной части
│   ├── cmd/server/main.go       # Точка входа
│   ├── internal/game/           # Игровой движок
│   ├── internal/server/         # HTTP, WS, RoundManager, боты, viewer
│   ├── config.json              # Конфигурация сервера
│   ├── build.sh / build.cmd     # Скрипты сборки
│   └── run.sh / run.cmd         # Скрипты запуска сервера
└── twclients/                   # Внешние клиенты
    ├── AGENTS.md                # Правила разработки клиентов
    ├── golang/                  # Go-клиент
    ├── python/                  # Python-клиент
    └── csharp/                  # C#-клиент
```

## 3. Архитектурные компоненты

### 3.1 Игровой движок (Engine)

**Файл:** `twserver/internal/game/engine.go`

Engine — единственный источник истины о состоянии игры. Он не знает о HTTP, WebSocket или клиентах. Все изменения состояния проходят через методы Engine.

**Основные методы (экспортируемые, `engine.go`):**

| Метод | Описание |
|-------|----------|
| `NewEngine(cfg Config)` | Создание нового движка |
| `Join(name string) (*Player, error)` | Регистрация игрока, возвращает ID + Token |
| `Authenticate(token string) (*Player, bool)` | Идентификация по токену |
| `SetConnected(playerID string, connected bool)` | Обновление статуса подключения |
| `Observation(playerID string) (*Observation, error)` | Снимок состояния игрока; включает допустимые цели действий (`expand_targets`/`attack_targets`/`fortify_targets`) — вычислители целей в движке неэкспортированные, публичный контракт — сами списки в Observation |
| `Submit(playerID string, msg ActionMessage) *SubmitResult` | Приём действия текущего хода: валидация сообщения (статус участника, тип, номер хода, состав — ровно одно действие без повтора); ресурсы, координаты и допустимость проверяются при разрешении хода (`applyActionLocked`), отказ — `RejectError` (результат всегда ненулевой); только ставит действие в очередь, ход не разрешает |
| `BeginRound()` | Отмечает начало раунда: обновляет метку `roundStarted` (первый ход получает полное окно `TurnDelay`); действия не трогает |
| `ResolveExpiredTurn() bool` | Единственный путь, продвигающий ход: разрешает ход, если он прожил полное окно `TurnDelay` (незавершённые игроки просто не участвуют); раньше окна отказывает |
| `RemainingTurnWindow() time.Duration` | Остаток окна текущего хода по часам движка (не отрицательный); нужен event loop для перезапуска таймера, сработавшего раньше окна |
| `ResumeRoundClock(pausedFor time.Duration) time.Duration` | Возобновление часов хода после паузы, возвращает остаток окна |
| `Leaderboard() []PublicPlayer` | Публичные снимки игроков |
| `Status() Status` | Статус матча (типизированная JSON-форма) |
| `Turn() int` | Текущий ход |
| `Results() []Result` | Все результаты матча |
| `ResultsForTurn(turn int) []Result` | Результаты конкретного хода |
| `TurnSignal() (int, <-chan struct{})` | Текущий ход + канал его разрешения (снимок согласован под RLock) |
| `WaitForTurn(turn int, ctx context.Context)` | Ожидание разрешения указанного хода |
| `IsGameOver() bool` | Проверка окончания игры |
| `Config() Config` | Конфигурация движка |
| `Players() map[string]*Player` | Внутренние игроки (только пакет server/bots, не JSON) |
| `Reset()` | Сброс состояния |
| `ResetStopped()` | Сброс флага остановки (флаг «матч остановлен» внутренний, наружу больше ничего не отдаётся) |
| `ClearTokens()` | Инвалидация всех токенов |
| `RemovePlayer(playerID string) bool` | Удаление игрока |
| `RemovePlayerReserved(playerID string) bool` | Удаление с резервированием имени до `Reset` (операторский `remove`) |
| `ClearPlayers()` | Очистка игроков |

**Типы данных:**

- **Config:** `MaxPlayers`, `MaxTurns`, `TurnDelay`, `Width`, `Height`, `MarkRate`, `MarkThreshold`
- **Player:** `ID`, `Name`, `Token`, `X`, `Y`, `Energy`, `Score`, `Connected`, `Eliminated`
- **Cell:** `X`, `Y`, `Owner`, `Health`, `Type` (`base`, `normal`, `resource`)
- **Observation:** `MatchID`, `PlayerID`, `Turn`, `GameOver`, `Width`, `Height`, `Energy`, `Score`, `Cells`, `Players`, `AvailableActions`, `ExpandTargets`, `AttackTargets`, `FortifyTargets`
- **Action:** `Type` (`expand`, `attack`, `fortify`, `pass`), `Target` (`Point`)
- **Point:** `X`, `Y`
- **Result:** `Turn`, `PlayerID`, `Action`, `Accepted`, `Reason`
- **PublicPlayer:** `ID`, `Name`, `X`, `Y`, `Score`, `Energy`, `Territory`, `Connected`, `Eliminated`

**Граница публичного контракта (AGENTS §11):** публичные JSON-модели API —
`Observation`, `PublicPlayer`, `Cell`, `Result`, `Status`, `Action`, `Point`,
`Event`; они собираются движком field-by-field как view-представления.
Внутренняя модель `Player` json-тегов не имеет и в JSON не сериализуется.
Форма `status` закреплена типом `game.Status` и тестом `TestStatus_JSONKeys`
(её читают клиенты Go/Python/C#). Изменение любого публичного поля — только
через спецификацию (§4.1 корневых правил).

**Правила Engine:**

1. Все поля защищены `sync.RWMutex`.
2. `Token` — 48-символьный hex (randomHex(24) → crypto/rand).
3. `tokenToPlayer` map связывает токен с playerID.
4. `pending` map — действия, ожидающие разрешения.
5. `gameOver` и `stopped` флаги управляют жизненным циклом.
6. `turnChanged` channel пересоздаётся после каждого разрешения хода.
7. `Config.Mark(territory)` — единственное правило итоговой оценки:
   округление `territory` по `MarkRate`, кламп `[0, MarkThreshold]`;
   слой вывода (RoundManager.resultsText / PrintResults) не пересчитывает оценку.

### 3.2 RoundManager

**Файл:** `twserver/internal/server/round_manager.go`

RoundManager — единственный координатор раундов. Один `run()` goroutine сериализует всю обработку действий и разрешение раундов.

**Основные методы:**

| Метод | Описание |
|-------|----------|
| `NewRoundManager(engine, gameStarted)` | Создание RoundManager |
| `Connect(playerID) (chan game.Event, int64)` | Подключение WS-игрока, возвращает outbound channel и generation |
| `ConnectBot(playerID) int64` | Подключение встроенного бота (без WS), возвращает generation |
| `Disconnect(playerID, generation) bool` | Отключение с проверкой generation; `true` — только если generation ещё актуален (фенс для отложенной очистки WS-хендлера) |
| `Forget(playerID)` | Снятие регистрации клиента |
| `SubmitAction(playerID, msg)` | Постановка действия в общую inbound очередь (с поколением соединения) |
| `SetActionOutcome(h)` | Колбэк результата действия для BotManager |
| `Pause()` / `Resume()` | Пауза / возобновление event loop |
| `Shutdown()` / `Stop()` / `Restart()` | Управление жизненным циклом |
| `Ready() <-chan struct{}` | Канал готовности event loop |
| `SetGameStarted(ch)` | Установка gameStarted канала |
| `SetResultsDir(dir)` | Директория для результатов |
| `SetGameOverHandler(fn)` | Обработчик окончания игры |

**Жизненный цикл события:**

1. **ACTION_ACCEPTED** — отправляется игроку, который отправил действие, сразу после принятия.
2. **TURN_RESOLVED** — транслируется всем подключённым клиентам при разрешении раунда.
3. **OBSERVATION** — отправляется каждому клиенту после TURN_RESOLVED.

Инвариант: `ACTION_ACCEPTED → TURN_RESOLVED → OBSERVATION`.

**Правила RoundManager:**

1. Один `run()` goroutine — единственный обработчик действий.
2. Единая bounded inbound очередь действий (`actionCh`, ёмкость
   `max(256, defaultMaxPendingActions × max_players)`) —
   WS-хендлер пишет в неё, `run()` читает. Очередь общая, но честность
   обеспечивает per-player лимит необработанных действий
   (`defaultMaxPendingActions` = 8): превышение — действие отклоняется с ERROR,
   нарушитель не может затормозить ходы остальных игроков.
3. Generation counter — предотвращает обработку действий от старых соединений:
   каждое действие снабжается поколением соединения при подаче, `run()`
   отбрасывает действия с устаревшим поколением.
4. Bounded outbound queue (capacity 256) — переполнение → disconnect.
5. `cleanupAll()` — закрывает все outbound-очереди при `StopGame` и после
   естественного завершения матча; заодно дренирует входную `actionCh` и
   сбрасывает per-participant счётчики — остаток действий завершённого матча
   не должен занять ёмкость общей очереди и заблокировать `SubmitAction`
   отправителей следующего. Сокеты здесь не закрывает: очередь
   дренирует writer-goroutine WS-хендлера, она же шлёт close-кадр и закрывает
   соединение — закрытие в `cleanupAll()` теряло последние события
   (например `GAME_OVER`) и давало клиентам аномальный close 1006.
6. Ход длится ровно `TurnDelay`: `run()` взводит дедлайн при входе в ход и
   разрешает ход только по его истечении (`Engine.ResolveExpiredTurn`) —
   `Submit` ход не разрешает, досрочного разрешения нет. Если дедлайн
   сработал раньше окна движка — при текущем жизненном цикле
   (`gameStarted`-фенс регистрации; часы хода стартуют в `BeginRound` до
   взведения таймера) это недостижимо, ветвь оставлена как страховка на
   случай его изменения: таймер перезапускается на остаток окна
   (`Engine.RemainingTurnWindow`), а не на полное `TurnDelay`. Пауза
   снимает таймер, `Resume` взводит его на остаток (`Engine.ResumeRoundClock`).
   Каждый перезапуск `Stop()`-ит предыдущий таймер. Итог: матч длится
   `max_turns × turn_delay` независимо от скорости клиентов.

### 3.3 HTTP-сервер

**Файл:** `twserver/internal/server/server.go`

Сервер предоставляет REST API и WebSocket для взаимодействия с клиентами.

**Маршруты (регистрируются в `Server.Handler()`, пакет `internal/server`):**

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| `GET` | `/health` | `Health` | Нет |
| `POST` | `/api/v1/join` | `Join` | Нет |
| `GET` | `/api/v1/state` | `State` | `Bearer TOKEN` |
| `GET` | `/api/v1/leaderboard` | `Leaderboard` | Нет |
| `GET` | `/api/v1/results` | `Results` | Нет |
| `POST` | `/api/v1/start` | `Start` | localhost-only (иначе 403) |
| `POST` | `/api/v1/stop` | `Stop` | localhost-only (иначе 403) |
| `POST` | `/api/v1/pause` | `PauseHTTP` | localhost-only (иначе 403) |
| `POST` | `/api/v1/resume` | `ResumeHTTP` | localhost-only (иначе 403) |
| `POST` | `/api/v1/remove` | `RemoveHTTP` | localhost-only (иначе 403) |
| `GET` | `/ws` | `WebSocket` | `Bearer TOKEN` (query/header) |
| `GET` | `/`, `/viewer` | `ServeViewerHandler` | Нет |
| `GET` | `/api/v1/viewer/` (поддерево: `state`, `events`, `history`) | `ServeViewerHandler` (внутренний диспатч по пути) | Нет |
| `*` | `/api/v1/` (catch-all неизвестных endpoint'ов) | `NotFound` (JSON-ошибка) | Нет |

**WebSocket:**

```
ws://localhost:8080/ws?token=YOUR_TOKEN
```

Токен передаётся через query parameter или `Authorization: Bearer` header.

WS-хендлер:
1. Аутентифицирует токен.
2. Upgrades соединение.
3. Устанавливает `Connected = true`.
4. Подключает к RoundManager.
5. Запускает goroutine для отправки событий (ping каждые 25 секунд).
6. Читает JSON-действия и передаёт в RoundManager.

**CORS:** Сервер устанавливает `Access-Control-Allow-Origin: *` для всех запросов.

### 3.4 Встроенные боты

**Файлы:** `twserver/internal/server/bot.go`, `bot_manager.go`, `bot_config.go`

**Интерфейс PlayerAgent:**

```go
type PlayerAgent interface {
    Decide(ctx context.Context, obs *game.Observation) (*game.Action, error)
    Name() string
    Strategy() string
}
```

**Стратегии:**

| Константа | Значение | Описание |
|-----------|----------|----------|
| `StrategyRandom` | `"random"` | Случайное действие |
| `StrategyAggressive` | `"aggressive"` | Приоритет атаки |
| `StrategyDefensive` | `"defensive"` | Приоритет защиты |
| `StrategyExpansion` | `"expansion"` | Приоритет расширения |
| `StrategySimple` | `"simple"` | Простая эвристика (совпадает с эталонной SimpleStrategy клиентов) |

**BotManager:**

- `NewBotManager(engine, rm, agents)` — создание с предсобранным списком агентов.
- `StartBotsOnDemand(count)` — запуск ботов по требованию (не автоматически); при установленной фабрике агентов пересобирает состав из конфигурации перед выбором.
- `SetAgentFactory(factory)` — фабрика пересборки списка агентов на каждом старте (production-проводка из `NewWithConfig`).
- `Shutdown()` — остановка всех ботов.
- `ResetContext()` — сброс контекста для нового раунда.
- `Count()` — количество запущенных ботов.
- `HumanPlayerCount()` — количество внешних игроков.
- `LogEntries()` — записи истории ботов для Viewer.
- `BotIDs()` — идентификаторы ботов.

**Правила ботов:**

1. Боты НЕ запускаются автоматически при старте сервера.
2. Боты запускаются через `StartBotsOnDemand()` при вызове `StartGame()`.
3. `BuildBotList(cfg *GameConfig)` — при `bots_enabled` создаёт `max_players` агентов с ротацией стратегий (aggressive → defensive → expansion → random → simple) и уникальными seed (base=42, +i). В production список пересобирается фабрикой (`SetAgentFactory`) на каждом `StartBotsOnDemand`, поэтому каждый матч начинается со свежими агентами и RNG-состояние не переносится между матчами; стартовый вызов в `NewWithConfig` только валидирует конфигурацию ботов.
4. Имена ботов: `Bot-aggressive-1`, `Bot-defensive-2`, `Bot-expansion-3`, `Bot-random-4`, `Bot-simple-5`.
5. Боты реализуют `PlayerAgent`, а не `IGameStrategy`.

### 3.5 Viewer (HTTP-визуализация)

**Файл:** `twserver/internal/server/viewer.go`

Viewer — HTTP-сервис с встроенным HTML-интерфейсом (через `//go:embed viewer.html`).

**Эндпоинты:**

| Path | Описание |
|------|----------|
| `/`, `/viewer` | HTML-страница |
| `/api/v1/viewer/state` | Текущее состояние игры (JSON) |
| `/api/v1/viewer/events` | SSE-стриминг (`text/event-stream`) |
| `/api/v1/viewer/history` | История действий ботов (JSON) |

**SSE-события:**

| Событие | Описание |
|---------|----------|
| `state` | Полный снимок состояния игры |
| `history` | История действий ботов |

**Фаза матча** — поле `phase` в снимке состояния; панель `Status` страницы
показывает его подпись (`Waiting` / `Playing` / `Paused` / `Stopped`).
Классифицирует фазу сервер, страница только выводит подпись.

| Фаза | Когда |
|------|-------|
| `waiting` | матч ещё не вошёл в игровой цикл: окно регистрации до `start` и после `stop` |
| `playing` | матч идёт, ходы разрешаются |
| `paused` | идущий матч поставлен на паузу оператором |
| `stopped` | матч дошёл до конца (`max_turns`), но оператор его ещё не остановил |

**Правила Viewer:**

1. `viewer.html` встраивается через `//go:embed viewer.html`.
2. SSE использует `EventSource` в браузере. Поток долговременный:
   `ServeEvents` взводит write-deadline перед каждой своей записью
   (окно `viewerWriteWait`, 30 с), а не снимает серверный дедлайн целиком.
   Снятый дедлайн убирает единственную границу записи: пир, который перестал
   читать (полное приёмное окно, без FIN), паркует хендлер навечно — утечка
   горутины, сокета и записи в `v.clients` на эндпоинте без аутентификации.
   Запись, не уложившаяся в окно, рвёт стрим тем же путём `unregister`, что и
   отключение клиента; `WriteTimeout` при этом стрим не рвёт, индикатор `Live`
   не мигает.
3. `StartMonitoring(ctx)` — фоновый goroutine, транслирующий обновления каждые 5 секунд.
4. Viewer не требует аутентификации.
5. `buildViewerState()` собирает данные из Engine, BotManager и фазы матча.
6. Флаги «матч идёт» и «пауза» принадлежат RoundManager (§3.2), поэтому
   Viewer читает их через узкий интерфейс `matchLifecycle`
   (`MatchStarted` / `MatchPaused`), а не через доступ к координатору.
7. `Viewer.NotifyChange()` внеочередно будит трансляцию `state` при смене
   фазы, которая не разрешает ход (`start`, `pause`, `resume`, `stop`).

**Кнопки управления матчем.** Между полем `Status` и
индикатором соединения страница показывает кнопку действия — `▶` (start),
`⏸` (pause) или `⏯` (resume): команда и символ зависят от фазы, кнопка одна —
и кнопку `⏹` (stop), которая в завершившемся матче показывается как `↻`. Это
`POST` на существующие консольные эндпоинты (§7-§10 api-spec), новых маршрутов
не появилось; сервер остаётся единственным источником решения о том, допустима
команда — страница лишь включает кнопку по полю `phase` и показывает текст
отказа:

| Фаза | Действие | Stop |
|------|----------|------|
| `waiting` | активна, `▶` — start | неактивна |
| `playing` | активна, `⏸` — pause | активна, `⏹` |
| `paused` | активна, `⏯` — resume | активна, `⏹` |
| `stopped` | неактивна | активна, `↻` |

`⏯` в паузе отличает возобновление идущего матча от запуска нового. `↻` в
фазе `stopped` отражает смысл нажатия: матч уже завершён, и команда `stop`
только закрывает его, возвращая сервер в окно регистрации; сам запрос при этом
остаётся `POST /api/v1/stop` — жизненный цикл матча по-прежнему решает сервер.
Кнопка без команды в текущей фазе показывает нейтральный символ (`▶` / `⏹`) и
остаётся неактивной, а не хранит символ предыдущей фазы.

Кнопки видны только при загрузке страницы с `localhost` / `127.0.0.1` /
`[::1]` и скрыты в HTML-записи матча. Ограничение по хосту страницы — UX:
реальную защиту даёт проверка `isLocalhost` в обработчиках HTTP-сервера (§3.3).

В простом списке участников поверх карты (легенда) рядом с каждым
зарегистрированным не-ботом показывается крестик `✕` — `POST /api/v1/remove` с
`player_id` клиента. Он появляется только в фазе `waiting` и
только там, где включены кнопки управления (живая страница + loopback):
после старта матча состав участников заморожен контрактом реконнекта, и
сервер отвечает `409`. Удаление переиспользует существующий путь отключения
до старта — `RoundManager.DropConnection` и удаление игрока в движке, те же
вызовы, что делает отложенная очистка WS-хендлера; консольной команды
`remove` нет (решение пользователя). В отличие от обрыва WS, операторское
удаление резервирует имя участника до полного перезапуска матча
(`Engine.RemovePlayerReserved`, сброс — в `Engine.Reset`): перерегистрация
отключённого клиента под прежним именем получает фатальный `409`, и
случайно запущенные копии не возвращаются в матч.

## 4. Внешние клиенты

**Директория:** `twclients/`

Каждый клиент состоит из одинаковых логических компонентов:

| Компонент | Описание |
|-----------|----------|
| **HTTP Client** | REST API: `join`, снимок состояния, `leaderboard` |
| **WebSocket Client** | Канал состояния (события) и отправки действий |
| **API Models** | Структуры данных, соответствующие контракту сервера |
| **Game Agent** | Алгоритм принятия решений (Strategy) |
| **Game Loop** | Основной цикл: observe → decide → submit → repeat |
| **Configuration** | Параметры подключения, имя игрока, таймауты |
| **Logging** | Дублирование вывода в stdout + log file |
| **Error Handling** | Сетевые ошибки, таймауты, невалидные ответы |

Все три клиента реализуют одну схему взаимодействия (twclients/AGENTS §6.1):
состояние берётся из потока событий WebSocket, действия уходят по тому же
сокету, HTTP служит для `join`, снимка состояния (восстановление, молчание
потока, финальный снимок) и `leaderboard`.

### 4.1 Go-клиент

**Структура:** `twclients/golang/`

- `cmd/client/main.go` — точка входа
- `internal/api/client.go` — HTTP API (`join` / `state` / `leaderboard`)
- `internal/api/ws.go` — WebSocket: read-pump событий + отправка действий
- `internal/config/config.go` — загрузка конфигурации
- `internal/game/loop.go` — игровой цикл
- `internal/models/models.go` — модели данных
- `internal/strategy/strategy.go` — интерфейс Strategy
- `internal/strategy/simple.go` — простая стратегия

**Особенность:** read-pump (`WSConnection`) раскодирует события в
буферизованный канал, сам шлёт ping и следит за дедлайном чтения; игровой цикл
ждёт `OBSERVATION` с номером хода больше уже сыгранного, при молчании потока
берёт ровно один HTTP-срез состояния.

### 4.2 Python-клиент

**Структура:** `twclients/python/`

- `main.py` — точка входа
- `client/api.py` — HTTP API + `websockets`
- `client/models.py` — модели данных
- `client/strategy.py` — IGameStrategy + стратегии
- `client/game_loop.py` — игровой цикл

**Особенность:** читателя-пумпа нет — цикл забирает события сам через
`await recv()` (`receive_event`), ping/pong держит библиотека
(`ping_interval=20`, `ping_timeout=10`). Остальное как у всех: ход играется по
`OBSERVATION` с новым номером, при молчании — один HTTP-срез.

### 4.3 C#-клиент

**Структура:** `twclients/csharp/`

- `Program.cs` — точка входа
- `Api/GameApiClient.cs` — HTTP API (`join` / `state` / `leaderboard`)
- `Api/WebSocketConnection.cs` — WebSocket: read-pump событий + отправка действий
- `Game/GameLoop.cs` — игровой цикл
- `Models/` — модели данных
- `Strategy/IGameStrategy.cs` — интерфейс стратегии
- `Strategy/SimpleStrategy.cs` — простая стратегия
- `Logger.cs` — dual writer (Console + file)
- `Config.cs` — разрешение настроек (CLI > config.json > defaults)
- `Wire.cs` — два общих `JsonSerializerOptions`: отправка и приём JSON
- `ShutdownSignals.cs` — SIGTERM отменяет тот же `CancellationTokenSource`, что и Ctrl+C (§13.1.7)

**Особенность:** read-pump кладёт события в ограниченный
`Channel<ServerEvent>` (64, `DropOldest`), дедлайн чтения ставится на каждый
`ReceiveAsync`. Цикл ждёт `OBSERVATION` нового хода; отдельного ожидания
вердикта действия нет — `ACTION_ACCEPTED` и `ERROR` это обычные события, а не
сигнал хода (twclients/AGENTS §6.1).

## 5. Жизненный цикл игры

### 5.1 Состояния

1. **Stopped** — сервер запущен, регистрация открыта, игра не началась.
2. **Started** — `StartGame()` вызван, боты запущены, ходы идут.
3. **Paused** — `Pause()` вызван, event loop заблокирован.
4. **GameOver** — `MAX_TURNS` достигнут; при этом устанавливается флаг
   `stopped` (регистрация закрыта до `StopGame()`/`StartGame()`). Игрок,
   не контролирующий ни одной клетки после разрешения хода, помечается
   `eliminated` и исключается из разрешения действий и начисления дохода.
5. **Reset** — `StopGame()` вызван, состояние сброшено, регистрация открыта.

### 5.2 StopGame

Вся последовательность выполняется под `s.mu`: параллельные `StopGame`
(или `StopGame` рядом со `StartGame`) не должны перемешивать `Stop`/`Restart`
— иначе два event loop обрабатывают один движок.

1. `engine.ClearTokens()` — инвалидация всех токенов.
2. `rounds.cleanupAll()` — закрытие всех outbound-очередей; WS-соединения
   закрывает writer-goroutine каждого хендлера после дренажа очереди
   (см. §4.5 twserver/AGENTS), а не этот вызов. Входная очередь действий при
   этом дренируется, а не закрывается (§3.2 правило 5).
3. `shutdownCancel()` — остановка Viewer monitoring.
4. `rounds.Stop()` — остановка event loop.
5. `rounds.SaveResultsOnStop()` — запись результатов матча, остановленного до
   естественного конца. Выполняется после остановки цикла и до
   сброса движка, поэтому в запись попадает фактическое состояние матча;
   сохранение сериализовано и не повторяется, если матч уже записан при
   завершении.
6. `engine.Reset()` — сброс состояния (флаг `stopped` этим вызовом не
   устанавливается).
7. `engine.ClearPlayers()` — очистка игроков.
8. `resetGameStartedLocked()` — пересоздание канала `gameStarted`
   (внутренний метод: вызывает `rounds.SetGameStarted(ch)` и требует `s.mu`).
   Экспортируемой `ResetGameStarted()` в коде нет — это мёртвый API, и тест
   `TestNoDeadLifecycleAPIs` запрещает его появление.
9. `botManager.Shutdown()` + `botManager.ResetContext()` — остановка ботов и
   новый контекст для следующего матча.
10. `rounds.Restart()` — перезапуск event loop (снимает match-scoped флаги
    `paused` и `resultsSaved`).
11. `engine.ResetStopped()` — разрешение новой регистрации.
12. Пересоздание shutdown context + `viewer.StartMonitoring(ctx)`.

Остановка процесса (`Server.Shutdown`, консольная команда `quit`) перед выходом
также вызывает `rounds.SaveResultsOnStop()` — матч, прерванный `quit`, оставляет
ту же запись результатов. После остановки игры `quit` выполняет
хук владельца процесса (`Server.SetShutdownHook`): `http.Server.Shutdown` с
ограниченным окном drain (остаток — принудительный `Close`) и закрытие файла
журнала; только затем процесс завершается.

### 5.3 Правила жизненного цикла

1. Игра НЕ начинается автоматически.
2. `StartGame()` запускает ботов для заполнения оставшихся слотов.
3. `StopGame()` сбрасывает ВСЁ: токены, соединения, состояние, ботов. Пауза тоже
   действует в границах матча: `StopGame` снимает её, а `StartGame`
   снимает паузу, нажатую в окне регистрации, чтобы следующий матч не стартовал
   замороженным.
4. После `StopGame` клиенты должны заново пройти `Join` для получения нового токена.
5. `gameOverHandler` — после окончания игры сервер ждёт Enter для остановки.

## 6. Конфигурация

### 6.1 Сервер (GameConfig)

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

Боты добивают свободные слоты до `max_players` при `StartGame` (число ботов не настраивается отдельно), стратегии назначаются последовательной ротацией. `bot_seed` — базовый seed генераторов ботов (бот i получает `bot_seed + i`; по умолчанию 42). `bot_decision_timeout` — ограничение одного вызова стратегии бота (по умолчанию 5s). `viewer_update_interval` — период периодических SSE-рассылок состояния (по умолчанию 5s). `turn_delay` — длительность каждого хода: сервер закрывает ход по истечении этого окна, а не по факту отправки действий, поэтому матч длится `max_turns × turn_delay`.

**Env-переменные:** `PORT`, `MAX_PLAYERS`, `MAX_TURNS`, `TURN_DELAY_SECONDS` (длительность хода в секундах; переопределяет `turn_delay` из config.json; прежнее имя `TURN_TIMEOUT_SECONDS` не читается).

`width`/`height` — размер поля: значение `<= 0` получает дефолт 40, дальше за границы диапазона 10…100 его клампит `NewEngine` (нижняя граница 10 — минимум стартовых позиций, верхняя 100 — потолок кадра OBSERVATION). Полная карта отправляется клиентам по WebSocket одним кадром OBSERVATION, и потолок держит этот кадр внутри минимального клиентского лимита приёма (1 MiB — дефолт `max_size` у Python).

`max_players` — верхняя граница клампа `NewEngine` само поле: значение выше `width × height` снижается до `width × height`, потому что каждый участник занимает собственную стартовую клетку (загрузчик и `MAX_PLAYERS` сверху не ограничивают). `mark_threshold <= 0` подменяется единой константой `game.DefaultMarkThreshold` (5) и в загрузчике, и в движке: при потолке оценки `<= 0` `Config.Mark` не даёт очков никому.

### 6.2 Клиенты

**Go/Python:**

```json
{
  "server": "http://127.0.0.1:8080",
  "player_name": "StudentBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "strategy": "simple",
  "max_retries": 10,
  "logs_dir": "logs"
}
```

**C#:**

```json
{
  "ServerUrl": "http://127.0.0.1:8080",
  "PlayerName": "StudentBot",
  "HttpTimeoutSeconds": 10,
  "Strategy": "Simple",
  "MaxRetries": 10,
  "LogsDir": "logs"
}
```

В репозиторных `config.json` клиентов и в дефолтах их кода указан явный
`http://127.0.0.1:8080`, а не `localhost`: при WSL2-пробросе `localhost`
может резолвиться в `[::1]`, и последовательный dial (Python, .NET) зависает
на IPv6-адресе (см. twclients/AGENTS.md §11).

**Приоритет:** CLI-флаги > config.json > значения по умолчанию — один стек у
всех трёх клиентов. Переменных окружения клиенты не читают вовсе (решение
пользователя от 14.12.2026, twclients/AGENTS §11.4): env-переопределение
`TERRITORYWARS_*` было только в C#-клиенте и убрано ради унификации; env
читает только сервер (§6).

## 7. Логирование

- Сервер: `logs/server.log` (контролируется `logs_dir` в `config.json`;
  относительный `logs_dir`, включая дефолт, разрешается относительно
  каталога конфиг-файла — api-spec §15, — со штатным `twserver/config.json`
  файл лежит в `twserver/logs/server.log`).
- Клиенты: stdout + log file в `logs_dir/player_name.log`.
- `logs/` — единственная директория для логов (не `.logs`).
- Директория `logs/` создаётся автоматически при запуске.

## 8. Игровая механика

- Карта: 40×40, торическая (координаты wrap-around через `% Width` / `% Height`).
- 30 позиций спавна (до `max_players`).
- Типы клеток: `base` (старт), `normal`, `resource`.
- Каждый игрок стартует с 5 energy и одной `base`.
- Одно действие за ход. Действия хода применяются все вместе на его границе
  (`resolveTurnLocked`): по одному действию от каждого игрока, отсутствующее
  заменяется `pass`. Внутри разрешения они применяются **последовательно в
  ротируемом порядке**: ID игроков сортируются и список сдвигается на
  `turn % len(players)`, чтобы постоянный первый ход не давал преимущества.
  Порядок заметен в конфликтах (две атаки на одну клетку в одном ходу), поэтому
  формулировка «одновременно» означает общий момент разрешения, а не
  параллельное выполнение.
- Пропущенное действие → `pass` по таймауту.
- Матч заканчивается после `MAX_TURNS` (по умолчанию 200).
- Energy: старт 5, +1 за ход плюс +1 за каждую свою resource-клетку, макс 20
  (формула закреплена в api-spec §13).
- Health клеток: normal старт 3, bases старт 5, макс 7.
- Очки: `expand` +1; взятие клетки атакой — атакующему +3, прежнему владельцу
  −2 (не ниже нуля); fortify/pass — без изменений. Дельты задокументированы
  в api-spec §13.

## 9. Тестирование

### 9.1 Сервер (Go)

```bash
cd twserver && go test -race -v ./...
```

| Файл | Что тестирует |
|------|--------------|
| `game/engine_test.go` | Join, Authenticate, Submit, Resolve, Timeout, Observation, Leaderboard, GameOver, неповторяемость player ID, спавн после `RemovePlayer` не занимает базу живого игрока, `RemovePlayer` сбрасывает health освободившейся клетки до 3 (как у новой neutral, а не захваченное значение), границы карты: `width`/`height` < 10 поднимаются до 10, а не подменяются дефолтом 40, и > 100 снижаются до 100 (кламп, а не отказ при старте), `max_players` > `width × height` снижается до размера поля, `mark_threshold <= 0` заменяется `DefaultMarkThreshold` |
| `game/event_wire_test.go` | wire-форма поля `turn` в событиях: для хода 0 поле отсутствует, отсутствующее поле читается как ход 0 |
| `game/join_name_test.go` | ограничение длины имени и отсев управляющих символов самим движком, а не только REST-обработчиком |
| `game/reserved_name_test.go` | резервирование имени при операторском удалении: `RemovePlayerReserved` отказывает имени в `Join` с фатальным маркером `removed by the operator`, `Reset` снимает резерв, обычный `RemovePlayer` имени не резервирует, кириллическое имя резервируется по байтам, вердикт резерва отличается от `already registered` |
| `server/join_name_test.go` | HTTP-валидация имени (длина, управляющие символы), запись регистрации в лог |
| `join_start_atomic_test.go` | гонка `/join` и `StartGame`: тело запроса приходит двумя частями, проверка «матч начат?» и `engine.Join` выполняются под одним удержанием `s.mu` — участник не может появиться после решения о старте |
| `game/turn_signal_test.go` | TurnSignal/WaitForTurn: согласованная пара (ход, канал) под одним RLock |
| `game/turn_window_test.go` | `Engine.RemainingTurnWindow()`: остаток окна хода при раннем срабатывании таймера цикла, неотрицательный ответ |
| `round_manager_test.go` | Connect, Disconnect, Generation, Action submission, Event ordering, Shutdown, Bounded queues, Concurrent submits, `MatchStarted`/`MatchPaused` — флаги фазы для вьюера, пауза снимается вместе с матчем, `DropConnection` закрывает соединение без generation и fence'ит отложенную очистку WS-хендлера — двойного удаления нет; per-participant лимит необработанных действий — `TestSubmitAction_PerPlayerPendingCap`, счётчик `pendingActions` переживает реконнекты и освобождается даже при дропе действия по stale-generation — `TestSubmitAction_PendingCountDrainsAcrossGenerations`; перезапуск цикла — через `Stop`/`Restart` (мёртвый `RoundManager.Reset()` удалён: он не останавливал цикл и не пересоздавал очередь) |
| `loop_running_test.go` | `TestRun_ClearsLivenessFlagBeforeSignallingExit`: снятие флага живости цикла (`loopRunning`) обязано произойти до `wg.Done` — `StopGame` вызывает `Restart()` сразу после `wg.Wait`, и отложенный clear вышедшего цикла мог закрыться уже после `loopRunning = true` у Restart и закрыть регистрацию на весь следующий матч; окно в несколько инструкций, тайминг-стресс его не ловит (0/300), пин — сам порядок defer'ов через инструментирование `recordExitDefers` |
| `turn_timer_test.go` | Stop таймера хода при re-arm (без утечек таймеров), Pause останавливает таймер хода сразу |
| `turn_pacing_test.go` | Темп матча: ход длится ровно `TurnDelay`, разрешения ходов приходят не раньше `TurnDelay` друг от друга, действия участников применяются в каждом ходу |
| `ws_deadline_test.go` | Молчаливый WS-клиент отключается по write deadline |
| `integration_test.go` | Реальные WS-клиенты через `httptest.Server`, action flow, timeout resolution, reconnect, event ordering, отказ `/ws` после естественного конца матча; человек с именем из бот-ротации через `/join` — `/start` успешен, остальные боты стартуют |
| `start_roster_test.go` | `StartGame` с пустым ростером отказывает (`canStartGame` отвечался вне `s.mu`, последний участник мог уйти до старта; пустой матч вечно крутил бы event loop), таймер хода не взводится с нулевым окном |
| `lifecycle_test.go` | Одновременный StartGame (один стартер), start/stop-шторм, StopGame параллельно с game-over обработчиком, concurrent Shutdown/ResetContext BotManager, отказ стартовать завершённый матч, quit в окне регистрации закрывает WS-соединения, состав матча полон к моменту ready, пауза из окна регистрации не замораживает следующий матч |
| `server/shutdown_order_test.go` | Порядок остановки: `rounds.Shutdown()` раньше `botManager.Shutdown()` — боты, стоящие в `select` на отправке в `actionCh` (cap 256) во время паузы, освобождаются, и `BotManager.Shutdown` (`wg.Wait`) возвращается; на обратном порядке тест падает по дедлайну |
| `cmd/server/main_test.go` | Таймауты `http.Server`, обрыв медленных клиентов (slow headers/body), CORS-preflight отвечает до роутинга, `resolvePort`: один и тот же разбор `PORT` для конфиг-пути и окружения |
| `routes_test.go` | `Server.Handler()`: неизвестный `/api/v1/*` → JSON 404, приоритет зарегистрированных маршрутов |
| `console_test.go` | Консоль: Enter после game over останавливает сервер, закрытый stdin → остановка на game over, Enter до game over — no-op, `results` — одна запись результата на матч и таблица без файла на середине матча, `quit` выполняет shutdown-хук после остановки игры |
| `bot_test.go` | CreateBot, все стратегии, BuildBotList, seed uniqueness, decision timeout |
| `action_queue_drain_test.go` | `cleanupAll` (путь `Stop`) дренирует `actionCh` перед пересборкой `pendingActions`: флуд действий завершённого матча не паркует отправителей следующего — после `Stop`/`Restart` новый флуд проходит без блокировки на `rm.actionCh <-` (очередь общая, `close` даёт busy-loop, переприсваивание поля — data race) |
| `bot_config_test.go` | LoadConfig, defaults (включая кламп `max_players` к `DefaultMaxPlayers`, `mark_threshold <= 0` к `DefaultMarkThreshold` и `max_turns` к единой константе `game.DefaultMaxTurns`), overrides, invalid JSON, file not found, negative values, `width`/`height` проходят в движок без отказа (кламп 10…100 — зона `NewEngine`), relative/absolute paths |
| `bot_manager_test.go` | StartBotsOnDemand, exceeds max players, Shutdown, LogEntries, concurrent start/shutdown; откат при сбое регистрации (имя с control-символом) и пропуск только занятого имени без отката состава; откат не удерживает `bm.mu` (бот, заблокированный на полной очереди `actionCh`, отпускается, и `Shutdown`/`wg.Wait` не встают мёртвым хватом) |
| `bot_rebuild_test.go` | пересборка списка агентов фабрикой на каждом старте матча (свежие объекты и RNG между матчами), прод-проводка `NewWithConfig` |
| `bot_error_turn_test.go` | запись `error` в историю бота при отказе Observation (окно `StopGame`-разборки, `ClearPlayers` до join goroutine'ов ботов) несёт фактический ход движка, а не 0 — иначе история вьюера обвиняет фантомный первый ход в отказе в конце матча |
| `viewer_test.go` | ServeIndex/ServeState/ServeHistory/ServeEvents (SSE), ServeViewerHandler (routing, JSON-404 под `/api/v1/`), no-cache заголовки SPA-фолбэка, buildViewerState, client removal, фазы матча `waiting → playing → paused → stopped → waiting` и их поле `phase`, `NotifyChange` вне очереди будит SSE-трансляцию |
| `viewer_sse_deadline_test.go` | SSE-стрим: `ServeEvents` взводит ограниченный write-deadline (`viewerWriteWait`) перед каждой записью — `TestServeEvents_ArmsBoundedWriteDeadline` (пин через `Unwrap`-recorder); реальный HTTP-сервер с `WriteTimeout` 400 мс продолжает доставлять события в окне 2 с — `TestServeEvents_StreamSurvivesWriteTimeout`, индикатор `Live` не мигает раз в минуту; пир, переставший читать, рвёт стрим по дедлайну и не паркует хендлер — `TestServeEvents_StalledPeerIsReaped` |
| `viewer_xss_test.go` | Имена игроков и тексты отказов экранируются в HTML вьюера (в т.ч. в снимке результатов) |
| `viewer_controls_test.go` | Кнопки управления матчем на странице (одна кнопка действия, символ кнопки стоп по фазе): расположение между `Status` и индикатором, медиа-символы (`▶`/`⏸`/`⏯`, `⏹` и `↻`), доступность по фазе, гейт по loopback-хосту страницы, скрытие в HTML-записи матча; консольные эндпоинты `start`/`stop`/`pause`/`resume` — `403` удалённому адресу и `200` с localhost без влияния на матч; крестик `✕` удаления клиента в легенде — только не-боты, только фаза `waiting`, только live+loopback, POST `/api/v1/remove` с `player_id`, в таблице результатов и в снимке крестиков нет; подпись кнопки действия берётся тем же полем, которое читает кнопка (`title`), — раньше всплывала `undefined`; глифы типа участника в таблице результатов (оба места перерисовки) и в легенде — `💻` встроенный бот, `🌐` внешний клиент, слов `Bot`/`Human` в разметке нет; цветная подложка бейджа убрана целиком (ни разметки, ни CSS-правил), в легенде глиф стоит перед именем — выравнивание по вертикали; колонки таблицы: пять для наблюдателя (Score скрыта, поле остаётся в состоянии), заголовки по центру, числа по правому краю, глифы по центру, заголовки `🚩`/`⚡` с подсказкой `title`, сортировка по клику сохранена; заголовок Status — пустая ячейка с подсказкой `title`, слово убрано; заголовки следуют за колонкой (Name слева, числовые справа), стрелка сортировки у `🚩`/`⚡` слева от символа, базовый текст заголовка чистится с обоих концов; колонка типа переставлена перед именем (как в легенде), заголовок `Type` — пустая ячейка с подсказкой `title`; таблица перестроена: колонка `#` с номерами строк без сортировки, глиф типа внутри ячейки игрока после swatch, заголовок `Player`, Territory после Player со стартовой сортировкой; стрелка сортировки согласована с порядком: `sortDir=true` — убывание в компараторе и `↓` в заголовке, стартовая разметка совпадает с начальным состоянием; подсветка записи истории по ключу `turn+player_id` с восстановлением после пересборки списка в каждом SSE-кадре |
| `viewer_idle_snapshot_test.go` | Трансляция без подписчиков не строит снимок: обход доски и маршалинг пропускаются (измеряются аллокации, не wall time), первый SSE-кадр отдаётся inline — никто не остаётся устаревшим; история-трансляция пропускается так же |
| `remove_test.go` | `POST /api/v1/remove`: `403` удалённому адресу, `405` на GET, `400` на кривой JSON и пустой `player_id`, `404` на неизвестный ID; успешное удаление закрывает WS-очередь, гасит токен (`/state` → `401`), снимает регистрацию, не трогает других участников и не удаляет игрока дважды (fence `DisconnectAndForget`); клиент без сокета удаляется с `disconnected: false`; после старта матча — `409` без влияния на состав, токен и соединение; резерв имени до `stop`: повторный `/join` с удалённым именем — `409` с маркером `removed by the operator`, другое имя регистрируется, после `stop` имя снова свободно |
| `results_save_race_test.go` | Одновременно вызванные `stop` и `quit` пишут один комплект файлов; ошибка записи освобождает флаг и позволяет повторить; `results` в середине матча не забирает запись у завершённого матча |
| `results_snapshot_test.go` | Пара файлов результатов (`txt` + автономный HTML-снимок), разрешение коллизий имён, экранирование payload — токены `<script>` не приходят из данных, записанный матч всегда в фазе `stopped` |
| `results_file_unique_test.go` | `uniqueResultsPair`: `txt` и `html` заявляются под одним суффиксом одной очерёдностью через `O_EXCL`, уже существующий файл с точным именем не усекается, две записи в одну секунду не дают пересечённую пару из разных матчей |
| `gameover_write_test.go` | `TestBroadcastGameOver_EventPrecedesResultsFileIO`: GAME_OVER попадает в очереди клиентов до файловой части результатов — медленный каталог результатов не задерживает событие конца матча и не вешает хендлеры за `s.mu` (порядок цепочки §15.8 правил сервера) |
| `ws_stop_race_test.go` | Подключение к `/ws` после `StopGame` не оставляет висящей регистрации, реконнект сохраняет игрока подключённым, WS-хендлер после game over снимает флаг `connected`, отказанная регистрация в WS-хендлере (нет исходящей очереди) не оставляет игрока с `connected=true` — флаг выставляется только после принятия регистрации |
| `ws_dead_loop_test.go` | после естественного game over event loop уже мёртв, а матч ещё не остановлен оператором: WS-регистрация и `ConnectBot` отказаны по признаку живости цикла — хендшейк, пересёкший финиш, не должен повесить действия в очередь, которую никто не читает (per-player счётчик тогда навсегда даёт «too many pending actions») |
| `ws_writer_test.go` | Тело writer-горутины WS — отдельная функция с `defer conn.Close()`: сокет закрывается на любом выходе — ошибка записи события, ошибка записи ping, опустошённая очередь событий; раньше две ветки ошибки записи только возвращались, и читатель держал хендлер живым до pong-дедлайна (`wsPongWait`, 120 с), всё это время игрок оставался зарегистрирован с `connected: true` для вьюера, `/api/v1/state` и лидерборда, хотя до него ничего не доходило |
| `launcher_csharp_test.go` | Сбой сборки C# в `run.cmd` отключает запуск C#-клиентов (устаревший DLL не стартует) |
| `launcher_eof_test.go` | Консоль `run.sh` на EOF завершается, а не крутится на 100% CPU; в `run.cmd` промпт `set /p` защищён guard'ом EOF, а перед ним сброс errorlevel (`ver >nul`) — leftover-единица от предыдущей команды иначе выдаёт ложное «stdin closed» ровно когда сервер лежит |
| `launcher_flags_test.go` | `run.sh`/`run.cmd` C#-клиента объявляют и разбирают один и тот же набор флагов из Usage-шапки; отказ по неизвестному флагу в обоих корневых лаунчерах и в `twclients/csharp/run.cmd` без проглатывания следующего аргумента; опция без значения во всех трёх клиентах — отказ с Usage: bash-парсер из `run.sh` извлекается и выполняется (голый флаг — ненулевой код, сообщение с Usage, парсер не доходит до запуска клиента; нормальная пара флаг/значение по-прежнему разбирается), для `run.cmd` — статический пин guard'а `%~2` и кавычек вокруг значений; `TestClientLaunchers_NativeFlagIsPassThroughNotDefault`: родной флаг лаунчера (`--log-level`/`--strategy`) доходит до клиента только когда оператор его передал — засеянный дефолт был CLI-флагом, молча переопределявшим config.json вразрез с §11.4 и с корневым `run.sh`; bash-половина гоняет реальный скрипт с echo-стабом клиента, cmd-половина статическая (пустой дефолт + флаг только в ветке `if not "%VAR%"==""`) |
| `launcher_focus_test.go` | В wt-режиме активной остаётся вкладка сервера; каждая строка `run.cmd` — корректный синтаксис cmd |
| `launcher_cleanup_test.go` | Фильтр командных строк уборки `q` в `run.cmd` матчит каждую строку запуска обоих режимов (окна и `wt`): для Go-клиента в отдельном окне между `twclient.exe` и `--name` стоит закрывающая кавычка — прежний шаблон с одним пробелом не матчился, и `q` глушил сервер/Python/C#, оставляя Go-клиентов на мёртвом сервере; проверяется якорь SCRIPT_DIR и то, что строка уборки не матчит сама себя (статический пин: cmd/WMI на Linux не исполняется) |
| `launcher_names_test.go` | Бинарники называются `twserver`/`twclient` (не `server`/`client`) в обеих оболочках — иначе `taskkill`/`pgrep` не отличают их от чужих процессов |
| `launcher_paths_test.go` | Пути к клиентам в `run.cmd` экранированы кавычками |
| `launcher_parity_test.go` | Паритет `run.sh`/`run.cmd`: бюджет готовности, наборы `-m` по каждому эндпоинту, pretty-print пунктов меню, проверка живости сервера; пункты start/stop/pause/resume отчитываются по HTTP-статусу (`%{http_code}`), а не по коду выхода curl; очистка `q` в `run.cmd` привязана к каталогу скрипта; перезапуск в Windows Terminal сохраняет пользовательские флаги; сводка перечисляет только реально запущенные группы клиентов и есть проверка доступности `uv` |
| `repo_refs_test.go` | `TestRepoCarriesNoFindingNumbers`: в трэкируемых файлах репозитория нет номеров находок аудит-трекера (комментарии, документы, разметка) — ссылки на трекер живут только в сообщениях коммитов |

### 9.2 Клиенты (Python)

```bash
cd twclients/python && uv run pytest tests/ -v
```

| Файл | Что тестирует |
|------|--------------|
| `test_api.py` | URL construction (http→ws, https→wss, trailing slash, port), WS-адрес из поля `websocket_url` join-ответа и его обновление при re-join, маскирование токена в логе (`redact_ws_url`, §12), набор успешных кодов join — 200/201, другие 2xx отказ, `open_timeout` handshake следует за `http_timeout`, keepalive-паритет (`ping_interval=20`, `ping_timeout=10`, §13.3), общий бюджет ожидания события, `submit_action` пишет в WS и не делает HTTP-запросов, сериализация Action/Observation, `pass` без ключа `target`; неразбираемый WS-кадр пропускается, сокет жив, бюджет ограничивает весь вызов |
| `test_config.py` | Разрешение настроек (§11.4): отсутствующий config-файл — не ошибка, а предупреждение и значения по умолчанию, приоритет флагов над файлом; нечисловые и неположительные `http_timeout`/`max_retries` → defaults с предупреждением, паритет с Go/C#; float-форма (`2.5`, `10.0`) для целых ключей отвергается, целочисленная строка `"10"` годна, JSON `true`/`false` под числовым ключом отвергается с предупреждением (§11.4); не-строковые значения строковых ключей → default с предупреждением, пробельные → default (§11.4); пробельное значение CLI-флага равно непереданному флагу и не затирает значение из файла — паритет с C# (`test_build_config_whitespace_cli_flags_fall_back_to_file`, §11.4); предупреждения `build_config` проигрываются через логгер после `setup_logging` (`test_main_flushes_config_warnings_to_the_log`); `--log-level` без ограничений argparse — регистр и произвольные значения через фолбэк; `--config` по умолчанию `config.json`; битый JSON и не-объект в конфиге — предупреждение и defaults без трейсбека; пустое `--config ""` — стек без файлов, предупреждение и defaults (`test_build_config_empty_config_path_warns_and_uses_defaults`), каталог вместо файла не молчаливая подмена — `load_config` проверяет `is_file()` (`test_load_config_directory_path_is_reported`, §11.4); usage-ошибка argparse — код выхода 1 с usage, паритет с Go/C# (`test_parse_args_usage_error_exits_one`, §13.1.7) |
| `test_models.py` | Serialization/deserialization (Point, Cell, PublicPlayer, Observation, Action, ActionMessage, JoinResponse, Event); у модели нет не-тороидального хелпера смежности |
| `test_strategy.py` | SimpleStrategy (empty cells, attack, expand, fortify, pass, defensive fallback); source-hygiene: `AggressiveStrategy` не дублирует сканеры `SimpleStrategy` — общие `_find_attack_target`/`_find_expand_target`/`_neighbors` на уровне модуля, классовые хелперы делегируют (`test_aggressive_does_not_duplicate_simple_target_scanners`) |
| `test_game_loop.py` | Игровая схема (§6.1) и игровой цикл на mock-API: общее состояние только из потока WS-событий, `OBSERVATION` нового хода, один HTTP-срез при молчании и переход в recovery при неудачном срезе, reconnect с re-join под новым токеном, ожидание следующей игры после game over и остановка при фатальном `join` и при исчерпании бюджета реконнектов, сентинель `DISCONNECTED`, обновление токена, логирование, финальный отчёт и лидерборд идут через логгер, а не через `print()`; фатальный вердикт join — `FatalRejoinError`, пауза бэк-оффа перед каждой попыткой без продвижения хода, отказ начального WS-dial ретраится через бюджет; недоступный `logs_dir` — предупреждение в stderr и работа без файлового лога; некорректные записи лидерборда не ломают отчёт (обращение через `.get`) |
| `test_main_interrupt.py` | Коды выхода `main()` при Ctrl+C (в обеих формах: KeyboardInterrupt из `asyncio.run` и изнутри корутины) и при SIGTERM — 0, а не 1 (§13.1.7); фатальный вердикт join — 1, исчерпанный бюджет реконнектов — 0 |

### 9.3 Клиенты (C#)

```bash
cd twclients/csharp && dotnet test Tests/
```

`dotnet test` в корне каталога тесты не запускает: решения (.sln) нет, а
корневой `TerritoryWars.Client.csproj` — это Exe-проект, исключающий
`Tests\**` из компиляции, поэтому команда в корне ограничивается restore
без тестового прогона. Тестовый проект — `Tests/TerritoryWars.Client.Tests.csproj`.

| Файл | Что тестирует |
|------|--------------|
| `Tests/StrategyTests.cs` | Decide returns valid action type, handles empty cells, attack/expand/fortify/pass, defensive fallback, energy constraints |
| `Tests/ConfigTests.cs` | ConfigLoader: defaults, чтение config.json, отсутствующий JSON-файл → defaults (`optional: true`), переопределение CLI-аргументами, переменные окружения не читаются (`Load_IgnoresTerritoryWarsEnvVars` — `TERRITORYWARS_*` не влияют ни на файл, ни на дефолты, §11.4), некорректные/неположительные числа → defaults с записью в `ClientConfig.Warnings` (печатается после `Logger.Init` строками `[CONFIG] Warning:`, паритет с `Config.Warnings` Go, §11.4), дробные `2.5`/`10.0` → defaults (§11.4), исправно читаемый файл не предупреждает вовсе, пустые/пробельные `ServerUrl`/`PlayerName`/`Strategy` в файле → defaults (паритет с Go «applies defaults for empty fields» и Python), а пустое/пробельное значение CLI-аргумента равно непереданному аргументу — сохраняется значение из файла (`Load_EmptyCliArgsFallBackToFileThenDefaults`, §11.4), путь лог-файла от имени игрока; разрешение пути `--config`: относительный путь привязан к текущему каталогу, `LoadSources` отдаёт стек и признак «файл найден» для одного и того же пути, проверка реальным запуском клиента из временного каталога; битый config.json — `[CONFIG] Error loading config: ...` в stderr и код выхода 1 (реальный запуск клиента через хелпер `ClientProcess`); пустой путь `--config ""` не роняет `AddJsonFile("")` — `LoadSources` сворачивает его в «файл не найден» (`LoadSources_EmptyConfigPathIsTreatedAsMissing`; реальный запуск того же случая — `ClientProcess_EmptyConfigPath_WarnsAndStartsOnDefaults` в `CliArgumentTests.cs`, §11.4) |
| `Tests/CliArgumentTests.cs` | Разбор CLI-аргументов: неизвестная опция и опция без значения — usage в stderr и код выхода 1 (реальный запуск клиента через хелпер `ClientProcess`); пустой `--config ""` — предупреждение и старт на дефолтах (`ClientProcess_EmptyConfigPath_WarnsAndStartsOnDefaults`, §11.4) |
| `Tests/LoggerTests.cs` | `Logger.Init`: недоступный `logs_dir` (каталог логов под regular-файлом) — предупреждение в stderr и работа без файлового лога, без исключения; запись в файл идёт только через защищённый helper, `Logger.Dispose` закрывает писатель под try/catch с предупреждением «closing the log file failed» — ошибка флеша при завершении не превращает штатный выход в краш (`Dispose_ClosesTheFileWriterUnderTheGuard`) |
| `Tests/JoinTests.cs` | Разбор join-ответов (200/201 → player+token, другие 2xx — 202/204/206 — отказ, 409 с телом ошибки сервера, невалидный JSON), классификация фатальных ошибок («game stopped», «already registered»); auth — по запросу: POST `/join` не несёт `Authorization` (в том числе после потери токена — прежний отозванный bearer не должен уходить на join), `/state` и `/leaderboard` несут свежий токен из join-ответа |
| `Tests/GameLoopTests.cs` | Игровая схема (§6.1) и цикл на mock-API: состояние только из WS-событий, `OBSERVATION` нового хода, один HTTP-срез при молчании и recovery при неудачном срезе, финальный снимок после `GAME_OVER` через HTTP, завершение после max reconnects при HTTP 401, пин 2-секундного бэк-оффа и его реальное выдерживание, выживание после game over с re-join и второй игрой, ожидание следующей игры при `game_over=true` с финальным лидербордом, остановка при фатальном `join` и при исчерпании бюджета во время ожидания, game over найден в ветке восстановления (409 на handshake) — ожидание без re-join, отказ от повторной отправки действия в том же ходу; исходы остановки различаются: `GameOutcome.Fatal` при фатальном вердикте join (код выхода 1) и `GameOutcome.Stop` при исчерпанном бюджете (код 0); ответ leaderboard без списка (или со списком не-массивом) — предупреждение `[GAME] Leaderboard response has no list`, а не молчаливая пустая таблица, и цикл продолжает ждать (`PrintFinalLeaderboard_ResponseWithoutList_WarnsAndKeepsWaiting`, паритет с Go `TestPrintFinalStateLeaderboardWithoutList`); бракованная запись в списке (не-объект, не-строковый `player_id`, не-числовой `score`) пропускается или читается через `ValueKind`, таблица продолжается с нумерацией как в Go/Python без ложной «Could not fetch leaderboard» (`PrintFinalLeaderboard_MalformedEntries_TableContinues`); `GAME_OVER` без единого наблюдения и с недоступным финальным снимком печатает финальный отчёт на синтезированном `GameOver=true` наблюдении и остаётся в ожидании следующей игры (`RunAsync_GameOverWithoutAnySnapshot_StillReportsGameOver`, §6.1 п.7) |
| `Tests/SignalTests.cs` | SIGTERM отменяет `CancellationTokenSource` и подавляет дефолтную диспозицию (143) — проверка на хост-процессе теста (`SigTerm_CancelsToken_InsteadOfKillingProcess`), без запуска бинарника; код выхода бинарника не пинится; путь graceful shutdown с кодом 0 — §13.1.7 (twclients/AGENTS) |
| `Tests/WebSocketLivenessTests.cs` | Живость канала состояния (§13.3): keepalive-числа и бюджет события совпадают с Go/Python, дедлайн чтения превращает молчаливого пира в ошибку соединения, heartbeat пира держит соединение живым, read-pump декодирует числа приёмными опциями `Wire.ReceiveOptions`, переполнение буфера событий сбрасывает старейшие, реконнект закрывает сокет предыдущего соединения, `CloseAsync` не потребляет флаг `_disposed` и освобождает сокет прежнего соединения на штатном пути выхода, `Dispose()` без зависания при безмолвном сервере, `Dispose()` во время активного приёма ждёт read-pump до обрыва сокета и не выставляет failure (`Dispose_DuringActiveReceive_ExitsQuietly`), `Dispose()` с истёкшим окном дренажа (памп жив) тоже выходит тихо: сокет уже абортнут, памп завершается сам, failure и «Connection lost» нет (`Dispose_WhilePumpOutlivesDrain_ExitsQuietly`, `pumpDrainTimeout` инъективен), плюс детерминированный source-hygiene-пин того же контракта — `_pumpCts`/`_writeLock` освобождаются только под guard'ом подтверждённого дренажа, а финальный catch пампа перепроверяет отмену до вердикта «connection lost» (`Dispose_ReleasesPumpResourcesOnlyUnderTheDrainedGuard`), у `GameApiClient` нет submitter'а действий и очереди |
| `Tests/WebSocketConnectionTests.cs` | Установка WS-соединения: handshake ограничен `http_timeout` (mock принимает TCP и молчит на upgrade); dial по пути из `websocket_url` join-ответа, пустое значение → `/ws` |
| `Tests/ActionSerializationTests.cs` | Wire-формат `ACTION`: `pass` без ключа `target`, целевое действие с `target` — паритет с Go/Python |
| `Tests/ModelSerializationTests.cs` | Разбор wire-формы ответов сервера моделью: `Observation` целиком, `Cell` без ключа `owner` (Go `omitempty`), `game_over: true`, `ServerEvent` без ключа `turn` → ход 0, событие с `observation`/`results`, `JoinResponse`, round-trip `ActionMessage` — тесты используют прод-опции `Wire.SendOptions`/`Wire.ReceiveOptions` |
| `Tests/ProjectHygieneTests.cs` | csproj клиента не содержит неиспользуемых пакетов: `Microsoft.Extensions.Logging.*` (логирование — собственный `Logger.cs`), `Microsoft.Extensions.Configuration.Binder` (конфиг читается индексатором `IConfiguration`) и `Microsoft.Extensions.Configuration.EnvironmentVariables` (остаток удалённого env-переопределения, §11.4) |
| `Tests/ClientProcess.cs` | не тест, а хелпер: запускает собранный бинарник клиента процессом (временный рабочий каталог, захват stdout/exit code) — нужен там, где поведение живёт только в реальном процессе (относительный `--config`, битый config.json, разбор CLI) |

### 9.4 Клиенты (Go)

```bash
cd twclients/golang && go test ./...
```

| Файл | Что тестирует |
|------|--------------|
| `cmd/client/main_test.go` | Коды выхода `run(ctx, args)`: 0 при отмене контекста, 1 при отказе join, неизвестной стратегии и битом config.json; фатальный вердикт re-join — код 1 без ретраев, паритет с Python/C#; паритет уровней `setupLogger`; отсутствующий config.json — работа на значениях по умолчанию с предупреждением; пробельные значения CLI-флагов равны непереданному флагу — берётся значение из файла (паритет с Python/C#, §11.4); недоступный `logs_dir` (путь логов под regular-файлом) — предупреждение в stderr и работа без файлового лога |
| `internal/config/config_test.go` | Загрузка конфигурации: defaults, разбор `http_timeout`/`max_retries`, подмена ненулевых значений; значение не своего типа у числового и у строкового ключа — соседние ключи читаются, ключ получает default, каждый такой ключ даёт запись в `Config.Warnings`, файл целиком не отказывается; неположительное число → default с предупреждением, дробная форма отвергается декодом в `int`; пробельные строковые значения считаются пустыми и получают default/консольный режим (паритет с C# `IsNullOrWhiteSpace`, §11.4); исправно читаемый файл не предупреждает вовсе; битый JSON и документ не-объект — ошибка; таблица ключей поключевого разбора совпадает с JSON-тегами структуры |
| `internal/models/models_test.go` | JSON-контракт моделей против сервера: snake_case-ключи, round-trip, `omitempty` у `owner`/`target`/`reason`, опциональные поля Event |
| `internal/api/client_test.go` | Join-хендшейк (200/201 → player/token/ws_url, другие 2xx — 202/204 — отказ, 409 с телом ошибки, невалидный JSON), `401` в `GetObservation`, WS-dial из `websocket_url`, `BuildActionMessage` (pass-конвенция) |
| `internal/api/ws_write_test.go` | Сериализация записей в WS под `-race` (ping/pong + 20k actions), у `api.Client` нет пути отправки действия, `SubmitAction` не читает состояние (§6.1) |
| `internal/api/ws_liveness_test.go` | Живость канала состояния (§13.3): keepalive-числа (ping 20 с, pong 10 с, дедлайн чтения 30 с) и бюджет события 10 с совпадают с Python/C#, дедлайн чтения обнаруживает молчаливого пира, собственный ping держит соединение живым, переполнение буфера событий (64) сбрасывает старейшие и не рвёт соединение, порядок оставшихся событий сохраняется — уходит старейшее, как в C# (`DropOldest`); лимит размера кадра чтения 4 МиБ; неразбираемый кадр пропускается без остановки цикла |
| `internal/game/loop_test.go` | Игровая схема (§6.1): состояние только из WS-событий, `OBSERVATION` нового хода, один HTTP-срез при молчании и реконнект при неудачном срезе, финальный снимок через HTTP; fatal-строки join и немедленный выход при фатальном re-join, пин 2-секундного бэк-оффа и бюджета события, отменяемость паузы бэк-оффа контекстом остановки, наследование `http_timeout` при re-join, game over из ветки восстановления — ожидание следующей игры |
| `internal/strategy/simple_test.go` | `SimpleStrategy`: приоритеты attack/expand/fortify/pass, выбор первой найденной цели атаки (§18.3), пороги энергии, оборонительная ветка, тороидальная смежность |

Подробные описания тестов клиентов — `twclients/AGENTS.md` §14.

## 10. Расхождения между клиентами

### 10.1 Получение состояния

Расхождений нет: все три клиента получают состояние из потока событий
WebSocket, HTTP — только снимок состояния при восстановлении, молчании потока
и в финале матча (twclients/AGENTS §6.1, §18.1). Различается только транспорт:
Go и C# читают события через read-pump в буфер (канал/`Channel` на 64
события), Python забирает событие из сокета прямо в цикле.

### 10.2 Стратегии

| Клиент | Доступные стратегии |
|--------|---------------------|
| Go | `simple` (единственная) |
| Python | `simple`, `aggressive` |
| C# | `Simple` (единственная) |

### 10.3 Приоритет действий в SimpleStrategy

Эталонная стратегия одинакова у всех трёх клиентов и у серверного
`simpleBot` (авторитетное описание — twclients/AGENTS §18.3). Решение
делится на две ветки по здоровью слабейшей собственной клетки:

| Ветка | Условие | Приоритет |
|-------|---------|-----------|
| Защитная | `health` слабейшей своей клетки ≤ 3 | fortify (энергия ≥ 2) → expand (энергия ≥ 1) → pass |
| Обычная | слабейшая клетка > 3 | attack (энергия ≥ 2) → expand (энергия ≥ 1) → fortify слабейшей клетки (энергия ≥ 2) → pass |

## 11. Известные ограничения MVP

1. Регистрация открыта и возвращает токены публично. Для экзамена — предсоздать список или защитить admin key.
2. `CheckOrigin` и CORS пермиссивны для локальной разработки.
3. Нет persistence, TLS, rate limiting, replay storage, admin authentication.
4. Наблюдение раскрывает все клетки. Добавить fog-of-war при необходимости.
5. Текущий ruleset намеренно мал. Нужен playtesting для баланса.
6. Round coordinator использует bounded outbound queue. Клиент, который не потребляет события, disconnects. Симметрично ограничен inbound: per-player лимит необработанных действий (§3.2, правило 2) — излишки отклоняются с ERROR, соединение не разрывается.

Полные списки принятых без фикса ограничений и журнал решений —
twserver/AGENTS §16 и `docs/history.md` (там же детали, не вошедшие в эту
сводку: дубли баз, порядок целевых списков, доход захваченной базы,
`match_id`, смешанный кадр вьюера).
