# Territory Wars Python Client

Python-клиент для игрового сервера [Territory Wars](../../README.rus.md). Регистрация, наблюдение за состоянием игры и отправка действий через WebSocket.

## Назначение

Этот клиент подключается к игровому серверу Territory Wars, регистрирует игрока и играет в игру с помощью настраиваемой стратегии. Он демонстрирует:

- Взаимодействие с HTTP API (`join`, re-join при переподключении, снимок
  состояния, таблица лидеров)
- Коммуникацию через WebSocket — канал состояния (события `OBSERVATION`) и
  канал действий
- Паттерн стратегии для игрового ИИ
- Надёжную обработку ошибок с повторными попытками

## Архитектура

```
main.py
  │
  ├── client/api.py      GameApiClient — HTTP (join/state/leaderboard) + WebSocket
  │       ├── register()     POST /api/v1/join
  │       ├── get_observation()  GET /api/v1/state
  │       ├── get_leaderboard()  GET /api/v1/leaderboard
  │       ├── connect()      WebSocket подключение
  │       ├── submit_action()  Отправка ActionMessage через WS
  │       └── receive_event()  Получение Event из WS
  │
  ├── client/models.py   Dataclass: Cell, PublicPlayer, Observation,
  │                       Action, ActionMessage, JoinResponse, Event
  │
  ├── client/strategy.py IGameStrategy (ABC), SimpleStrategy,
  │                       AggressiveStrategy, build_strategy()
  │
  └── client/game_loop.py GameLoop — оркестратор основного игрового цикла
```

### Поток данных

```
1. Регистрация → JoinResponse(player_id, token, websocket_url)
2. Создание GameApiClient(token)
3. GameLoop.run():
   a. Подключение WebSocket → сервер присылает CONNECTED + OBSERVATION
   b. Цикл:
      - strategy.decide(observation) → Action
      - submit_action(ActionMessage) в тот же WebSocket
      - ожидание OBSERVATION с ходом больше уже сыгранного; STILL_ALIVE /
        ACTION_ACCEPTED / TURN_RESOLVED / ERROR — обычные события, а не
        сигналы хода
      - если событийный поток молчит 10 с, берётся ровно один снимок
        GET /api/v1/state: ход новее — ожидание закончено, ход прежний —
        матч на паузе, запрос не удался — соединение полутяжёлое и
        работает recovery-тропа
   c. конец матча: последний OBSERVATION несёт game_over=true; если же о конце
      сообщило событие GAME_OVER без полезной нагрузки, финальный снимок
      читается через HTTP. Печать, после чего клиент ждёт следующую игру
```

Та же схема реализована в эталонных клиентах на Go и C#
(`twclients/AGENTS.md` §6.1).

## Установка

### Требования

- Python 3.12+
- [uv](https://github.com/astral-sh/uv) — быстрый установщик пакетов Python

### Установка зависимостей

```bash
uv sync
```

Устанавливает:
- **httpx** — HTTP-клиент (в клиенте используется синхронный `httpx.Client`; HTTP-вызовы блокируют событийный цикл)
- **websockets** — WebSocket-клиент: получает события состояния, отправляет
  действия и сам держит соединение живым (`ping_interval=20`, `ping_timeout=10`)
- **pytest** (dev-группа) — запуск юнит-тестов из каталога `tests/`

### Запуск тестов

```bash
uv run pytest tests/ -v
```

## Использование

### Быстрый старт

```bash
# Регистрация и игра с настройками по умолчанию
uv run python main.py --server http://127.0.0.1:8080 --name MyBot

# Использовать файл конфига
uv run python main.py --config config.json

# Режим отладки
uv run python main.py --config config.json --log-level DEBUG
```

### Аргументы командной строки

| Аргумент | Описание | По умолчанию |
|----------|----------|--------------|
| `--server` | URL сервера (например, `http://localhost:8080`) | `http://127.0.0.1:8080` |
| `--name` | Имя игрока | `StudentBot` |
| `--config` | Путь к JSON-файлу конфига | `config.json` |
| `--log-level` | Уровень логирования: DEBUG, INFO, WARN, WARNING, ERROR (регистр не важен; недопустимое значение — откат на `INFO` с предупреждением) | `INFO` |

`run.sh` / `run.cmd` запускают клиента через `uv` и принимают тот же набор
опций: `--name`, `--config`, `--log-level`; неизвестная опция — ошибка с
подсказкой Usage.

### Файл конфигурации

Файл `config.json` уже содержит пример конфигурации:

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

В поставляемом `config.json` указан явный `127.0.0.1` вместо `localhost`:
в некоторых окружениях (например, WSL2 с пробросом localhost) `localhost`
резолвится сначала в `::1`, и попытка соединения зависает вместо отката
на IPv4. Встроенное значение по умолчанию — тоже `http://127.0.0.1:8080`.

| Ключ | По умолчанию | Описание |
|------|--------------|----------|
| `server` | `http://127.0.0.1:8080` | Базовый URL сервера |
| `player_name` | `StudentBot` | Имя игрока для регистрации |
| `http_timeout` | `10` | Таймаут HTTP-запросов и WS-handshake в секундах |
| `log_level` | `INFO` | DEBUG, INFO, WARN, WARNING, ERROR (`WARN` = `WARNING`; неизвестное значение → INFO с предупреждением в логе) |
| `strategy` | `simple` | Название стратегии (см. ниже) |
| `max_retries` | `10` | Максимум переподключений WebSocket перед завершением |
| `logs_dir` | `""` (без файла) | Каталог для `logs_dir/имя_игрока.log` |

Отсутствующий файл конфигурации (например, из-за опечатки в `--config`) — не
ошибка: клиент остаётся на значениях по умолчанию из таблицы и пишет в лог
предупреждение с именем файла. Файл, который не является корректным JSON,
обрабатывается так же — предупреждение и значения по умолчанию. Это осознанное
отличие от Go и C# клиентов: там битый config — ошибка запуска с кодом выхода 1.

Значение ключа, которое нельзя использовать, фатальным не является: ключ
получает значение по умолчанию, остальные ключи читаются как обычно, а клиент
пишет предупреждение с именем ключа (после инициализации логгера). Так
обрабатываются неположительные (`0`, `-1`) и любые дробные (`2.5`, `10.0`)
значения целых ключей, а пустые или состоящие из пробелов строковые значения
(`server`, `player_name`, `strategy`) заменяются default. Число, записанное
строкой (`"http_timeout": "10"`), читается исправно — как в C# и в отличие от
Go, где такой ключ получает default.

Вывод идёт в stdout и, если задан `logs_dir`, в `logs_dir/<имя_игрока>.log`.

Доступные стратегии:
- **`simple`** — оборонительный режим при здоровье слабойшей своей клетки ≤ 3 (fortify → expand → pass); иначе attack (стоит 2) → expand (стоит 1) → fortify (стоит 2) → pass
- **`aggressive`** — всегда атакует (стоит 2) при наличии соседнего противника, затем expand, затем fortify только повреждённых клеток (health ≤ 3), затем pass; оборонительного режима нет

Примечание: в Python есть обе стратегии `simple` и `aggressive`; в Go- и C#-клиентах реализована только `simple`.

## Как написать собственную стратегию

Наследуйте `IGameStrategy` и реализуйте метод `decide`:

```python
from client.strategy import IGameStrategy
from client.models import Action, Observation, Point

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Пример: expand в первую соседнюю нейтральную клетку
        owned = observation.get_owned_cells()
        for cell in owned:
            for dx, dy in [(-1, 0), (1, 0), (0, -1), (0, 1)]:
                # Карта тороидальная — координаты заворачиваются.
                nx = (cell.x + dx) % observation.width
                ny = (cell.y + dy) % observation.height
                target_cell = next(
                    (c for c in observation.cells if c.x == nx and c.y == ny),
                    None,
                )
                if target_cell and target_cell.owner == "" and observation.energy >= 1:
                    return Action(type="expand", target=Point(x=nx, y=ny))
        return Action(type="pass")
```

Затем зарегистрируйте в `build_strategy()`:

```python
# В strategy.py
def build_strategy(name: str) -> IGameStrategy:
    strategies = {
        "simple": SimpleStrategy,
        "aggressive": AggressiveStrategy,
        "my_strategy": MyStrategy,
    }
    cls = strategies.get(name.lower())
    if cls is None:
        raise ValueError(f"Unknown strategy: {name}. Available: {list(strategies.keys())}")
    return cls()
```

Или используйте напрямую в коде (`GameLoop.run()` — корутина, её нужно дождаться):

```python
import asyncio

from client.api import GameApiClient
from client.game_loop import GameLoop
from client.strategy import IGameStrategy
from client.models import Action, Observation

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        return Action(type="pass")  # заглушка

async def main() -> None:
    join = GameApiClient.register("http://127.0.0.1:8080", "MyBot")
    api = GameApiClient(base_url="http://127.0.0.1:8080", token=join.token)
    loop = GameLoop(api_client=api, strategy=MyStrategy(), max_retries=10)
    try:
        await loop.run()
    finally:
        await api.close()

asyncio.run(main())
```

## Справочник API

### GameApiClient

```python
# Регистрация (статический метод, синхронный HTTP)
join = GameApiClient.register("http://127.0.0.1:8080", "MyBot")

# Создание экземпляра
client = GameApiClient(base_url="http://127.0.0.1:8080", token=join.token)

# Синхронные HTTP-методы (httpx.Client)
obs = client.get_observation()             # GET /api/v1/state
data = client.get_leaderboard()            # GET /api/v1/leaderboard

# Корутины (WebSocket) — их нужно дождаться
await client.connect()                     # открыть WebSocket
await client.submit_action(action_message) # отправить ActionMessage
event = await client.receive_event()       # одно событие (таймаут по умолчанию 10 с)
await client.close()                       # закрыть WebSocket + HTTP-клиент
```

### Модель Observation

```python
obs = client.get_observation()
print(f"Ход: {obs.turn}")
print(f"Очки: {obs.score}")
print(f"Энергия: {obs.energy}")
print(f"Клетки: {len(obs.cells)}")
print(f"Свои: {len(obs.get_owned_cells())}")
print(f"Валидная координата (5,5): {obs.is_valid_coord(5, 5)}")
```

### ActionMessage

```python
from client.models import Action, ActionMessage

msg = ActionMessage(
    type="ACTION",
    turn=obs.turn,
    actions=[Action(type="expand", target=Point(x=10, y=20))],
)
await client.submit_action(msg)
```

## Диагностика

### Connection refused

```
22:34:39 [INFO] client.api: Registering player: Tester
22:34:39 [ERROR] territory_wars: Registration failed: [Errno 111] Connection refused
```

Все строки клиент пишет через `logging` в формате
`HH:MM:SS [LEVEL] logger: сообщение`, поэтому в примерах ниже префикс
показан. На уровне `INFO` библиотека `httpx` дополнительно логирует каждый
свой HTTP-запрос. Клиент завершается с кодом 1.

**Решение:** Убедитесь, что сервер запущен:
```bash
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

### Token Unauthorized

```
22:35:00 [WARNING] client.game_loop: Connection lost — attempting recovery
22:35:00 [INFO] client.game_loop: State check failed (token invalidated?) observation failed with status 401: unauthorized
22:35:00 [INFO] client.api: Registering player: PyTester
22:35:00 [INFO] client.game_loop: Re-joined and reconnected to WebSocket
```

**Решение:** Получите новый токен через `POST /api/v1/join` — клиент делает это
сам. Токен остаётся действительным при переподключении WebSocket, но
`POST /api/v1/stop` инвалидирует все токены — после этого всем клиентам нужно
заново зарегистрироваться. Перед переподключением клиент проверяет токен через
HTTP: живой токен переиспользуется, отказавший — ведёт к re-join.

### Action Rejected

Клиент пишет вердикт сервера из события `ERROR` в журнал:

```
22:35:01 [ERROR] client.game_loop: Server error: not enough energy
```

Причины отклонения формулирует сервер:
- `"target must be adjacent to your territory"` — цель expand/attack должна быть рядом с вашей клеткой
- `"not enough energy"` — expand стоит 1, attack/fortify стоит 2
- `"target is outside the map"` — координаты должны быть в пределах [0, width) × [0, height)
- `"stale turn: current turn is N"` — действие дошло уже после того, как его ход разрешился
- `"action already submitted for this turn"` — цикл сам этого не делает; если
  такая строка появилась, ваша стратегия отправляет больше одного действия за ход

Отклонённое действие стоит хода; повторно клиент его не отправляет.

### Молчание событийного потока

```
22:35:04 [INFO] client.game_loop: Event stream silent, state unchanged — game may be paused or waiting to start, continuing to wait (turn 7)
```

**Решение:** Ничего не нужно — это штатный запасной путь протокола, а не ошибка.
Через 10 с без событий клиент берёт ровно один снимок `GET /api/v1/state`. Если
ход в нём новее — ожидание закончено, и этот ход играется; если тот же — матч на
паузе или ещё не начат, поэтому клиент ждёт дальше, не переподключаясь и не
отправляя второе действие для уже сыгранного хода.

Если сам запрос снимка не удался, соединение полутяжёлое (TCP выглядит живым, но
ничего не приносит):

```
22:35:06 [WARNING] client.game_loop: Event stream silent and state check failed: timed out
```

**Решение:** Тоже ничего — клиент считает это потерей соединения и запускает
восстановление: проверка токена через HTTP, переподключение с ним или re-join за
новым токеном, затем переподключение WebSocket.

### Strategy Not Found

```
22:35:28 [ERROR] territory_wars: Unknown strategy: foo. Available: ['simple', 'aggressive']
```

**Решение:** Используйте `simple` или `aggressive`, или добавьте свою стратегию в `build_strategy()`.

## Структура файлов

```
twclients/python/
├── README.md
├── README.rus.md
├── pyproject.toml
├── config.json
├── main.py
├── client/
│   ├── __init__.py
│   ├── api.py
│   ├── game_loop.py
│   ├── models.py
│   └── strategy.py
├── run.sh / run.cmd              # Скрипты запуска
└── tests/
    ├── __init__.py
    ├── test_models.py
    ├── test_strategy.py
    ├── test_game_loop.py
    ├── test_config.py
    ├── test_api.py
    └── test_main_interrupt.py
```

## Лицензия

Этот клиент предоставлен «как есть» в образовательных целях.
