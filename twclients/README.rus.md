# Territory Wars — External Game Clients

Готовые клиенты для подключения к серверу Territory Wars на Python, C# и Go.

## Назначение

Эти клиенты предоставляют студентам рабочую основу для разработки собственных игровых алгоритмов. Каждый клиент:

- Подключается к серверу по HTTP API и WebSocket
- Регистрирует игрока и получает токен сессии
- Получает состояние игры (Observation) событиями WebSocket
- Отправляет действия (Actions) через WebSocket
- Работает автономно: после окончания матча ждёт следующую игру

## Общая архитектура

Каждый клиент состоит из одинаковых логических компонентов:

| Компонент | Описание |
|-----------|----------|
| **HTTP Client** | REST API: `join`, снимок состояния, `leaderboard` |
| **WebSocket Client** | Канал состояния (события сервера) и отправка действий |
| **API Models** | Структуры данных, соответствующие контракту сервера |
| **Game Agent** | Алгоритм принятия решений (Strategy) |
| **Game Loop** | Основной игровой цикл: observe → decide → submit → repeat |
| **Configuration** | Параметры подключения, имя игрока, таймауты |
| **Logging** | Информирование о ходе игры |
| **Error Handling** | Обработка сетевых ошибок, таймаутов, некорректных ответов |

## Как клиент общается с сервером

Все три клиента используют одну схему (спецификация — `AGENTS.md` §6.1):

| Канал | Назначение |
|-------|-----------|
| WebSocket | состояние (события сервера) и действия |
| HTTP | `join`, снимок состояния, `leaderboard` |

- Сразу после WebSocket-хендшейка сервер присылает `CONNECTED` + `OBSERVATION`,
  а после каждого разрешённого хода — `TURN_RESOLVED` + `OBSERVATION`.
- Ход играется, когда пришёл `OBSERVATION` с номером больше уже сыгранного.
  `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` и `ERROR` — обычные события,
  а не сигналы хода, и второе действие для того же хода не отправляется.
- Если 10 с не приходит ни одно событие, берётся ровно один снимок
  `GET /api/v1/state` — это запасной путь, а не опрос по таймеру. Любое событие,
  включая heartbeat `STILL_ALIVE`, перезапускает этот отсчёт, поэтому матч на
  паузе с живым потоком состояние по HTTP не читает.
- При естественном конце матча последний `OBSERVATION` уже несёт
  `game_over: true` и финальное состояние; событие `GAME_OVER` полезной нагрузки
  не несёт, поэтому клиент, узнавший о конце из него, читает финальный снимок
  через HTTP. После этого клиент ждёт следующую игру, а не выходит.

## HTTP-протокол

### Регистрация
```
POST /api/v1/join
Content-Type: application/json

{"name": "PlayerName"}

Response: {"player_id": "p01", "token": "...", "websocket_url": "/ws"}
```

### Получение состояния игры
```
GET /api/v1/state
Authorization: Bearer TOKEN

Response: Observation JSON
```

Используется для одного снимка при молчании потока событий, для финального
снимка, когда конец пришёл событием `GAME_OVER` без полезной нагрузки, и для
ожидания следующей игры — а не как опрос каждый ход.

### Получение таблицы лидеров
```
GET /api/v1/leaderboard

Response: {"status": {...}, "leaderboard": [...], "results": [...]}
```

### Отправка действий
Действия отправляются через WebSocket:
```
ws://localhost:8080/ws?token=YOUR_TOKEN

Message: {"type": "ACTION", "turn": 0, "actions": [{"type": "expand", "target": {"x": 20, "y": 4}}]}
```

### Observation (состояние игры)
```json
{
  "match_id": "string",
  "player_id": "string",
  "turn": 0,
  "game_over": false,
  "width": 40,
  "height": 40,
  "energy": 5,
  "score": 0,
  "cells": [{"x": 0, "y": 0, "owner": "p01", "health": 5, "type": "base"}],
  "players": [{"player_id": "p01", "x": 20, "y": 20, "score": 0, "connected": true, "eliminated": false}],
  "available_actions": ["expand", "attack", "fortify", "pass"]
}
```

### Action (действие)
```json
{"type": "expand", "target": {"x": 20, "y": 4}}
```

Допустимые типы действий:
- **expand** — захватить соседнюю нейтральную клетку (стоит 1 энергию)
- **attack** — атаковать соседнюю клетку врага (стоит 2 энергии)
- **fortify** — укрепить свою клетку (+2 здоровья, стоит 2 энергии)
- **pass** — пропустить ход (бесплатно)

## Установка и запуск

### Python Client

**Требования:** Python 3.12+, [uv](https://github.com/astral-sh/uv)

```bash
cd twclients/python
uv sync
uv run python main.py --name PythonClient --config config.json
```

Или с аргументами командной строки:
```bash
uv run python main.py --server http://localhost:8080 --name "MyBot"
```

### C# Client

**Требования:** .NET 10 SDK

```bash
cd twclients/csharp
dotnet restore
dotnet run -- --server http://localhost:8080 --name "MyBot" --strategy Simple
```

Или с конфигурационным файлом:
```bash
dotnet run -- --config config.json
```

### Go Client

**Требования:** Go 1.22+

```bash
cd twclients/golang
go mod tidy
go build -o bin/twclient ./cmd/client/
./bin/twclient --name MyBot --config config.json
```

Или с аргументами командной строки:
```bash
./bin/twclient --server http://localhost:8080 --name "MyBot" --log-level DEBUG
```

## Запуск всех клиентов

### Скрипт `run.sh`

Запускайте его из корня репозитория (`run.sh` / `run.cmd` лежат там, а не в
`twclients/`):

```bash
# Запустить сервер + все 15 клиентов (по умолчанию)
./run.sh

# Запустить сервер + 15 клиентов (без ботов)
./run.sh --no-bots

# Пропустить конкретный язык
./run.sh --no-go --no-python
```

При старте игры сервер сам заполняет свободные слоты встроенными ботами —
по одному на свободный слот (`max_players − зарегистрированные_клиенты`;
количество ботов не является отдельным параметром конфигурации). При
значениях по умолчанию (`max_players: 30`) и 15 клиентах это 15 ботов.

### Запуск 5 копий каждого клиента

```bash
# Go
cd twclients/golang
for i in 1 2 3 4 5; do
  nohup ./bin/twclient --name "GoClient$i" &
done

# Python
cd twclients/python
for i in 1 2 3 4 5; do
  uv run python main.py --name "PythonClient$i" &
done

# C#
cd twclients/csharp
dotnet publish -c Release
for i in 1 2 3 4 5; do
  dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "CSharpClient$i" --strategy simple &
done
```

## Стратегии

### Simple — базовая стратегия

Все три клиента включают стратегию `simple`, которая:

1. **Анализирует территорию** — определяет свои клетки и соседние нейтральные/вражеские
2. **Оценивает ресурсы** — проверяет уровень энергии
3. **Выбирает действие** по приоритету:
   - **Attack** — если есть энергия (≥2) и соседние вражеские клетки
   - **Expand** — если есть энергия (≥1) и соседние нейтральные клетки
   - **Fortify** — если есть энергия (≥2) и свои клетки (укрепляется
     слабейшая своя клетка, без порога здоровья в обычной ветке)
   - **Pass** — если нет допустимых действий

   Оборонительный режим: когда здоровье слабойшей своей клетки ≤ 3, все три клиента
   пропускают ветку attack и используют **fortify → expand → pass**.

Примечание: в Python-клиенте есть также стратегия `aggressive` — вариант с атакой
приоритетом и без оборонительного режима. В Go- и C#-клиентах реализована только
`simple`.

## Как написать собственную стратегию

### Python

```python
from client.strategy import IGameStrategy
from client.models import Observation, Action, Point

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Ваш алгоритм здесь
        return Action(type="expand", target=Point(x=10, y=10))
```

Зарегистрируйте в `build_strategy()`:
```python
def build_strategy(name: str) -> IGameStrategy:
    strategies = {
        "simple": SimpleStrategy,
        "my_strategy": MyStrategy,
    }
    return strategies[name]()
```

### C#

```csharp
using TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        // Ваш алгоритм здесь
        return new Action { Type = "expand", Target = new Point { X = 10, Y = 10 } };
    }
}
```

Зарегистрируйте в `Program.cs`:
```csharp
IGameStrategy strategy = strategyName.ToLower() switch
{
    "simple" => new SimpleStrategy(),
    "my_strategy" => new MyStrategy(),
    _ => throw new ArgumentException(...)
};
```

### Go

```go
package strategy

import "twclient/internal/models"

type MyStrategy struct{}

func (s *MyStrategy) Decide(observation *models.Observation) *models.Action {
    // Ваш алгоритм здесь
    return &models.Action{Type: "expand", Target: &models.Point{X: 10, Y: 10}}
}
```

Зарегистрируйте в `cmd/client/main.go`:
```go
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
    switch strings.ToLower(strategyName) {
    case "simple":
        return strategy.NewSimpleStrategy(logger), nil
    case "my_strategy":
        return &MyStrategy{}, nil
    default:
        return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
    }
}
```

Неизвестное имя стратегии — фатальная ошибка: `createStrategy` возвращает
ошибку, клиент завершается с кодом 1. Отката на `simple` нет — клиент не должен
играть алгоритм, который не был указан в конфигурации.

## Игровая механика

### Карта

- Размер: 40 × 40
- **Тороидальная** — координаты wrap-around: `(x + 1) % Width`, `(y + 1) % Height`
- 30 позиций спавна
- Типы клеток: `base` (база), `normal` (обычная), `resource` (ресурсная)

### Правила

- Каждый игрок начинает с 5 энергии и одной базы
- Одно действие на ход
- Все действия разрешаются одновременно в конце раунда
- Пропущенное действие становится `pass` по таймауту
- Матч заканчивается после `MAX_TURNS` (по умолчанию 200)

### Энергия

| Действие | Стоимость |
|----------|-----------|
| `expand` | 1 |
| `attack` | 2 |
| `fortify` | 2 |
| `pass` | 0 |

### Здоровье клеток

- Обычные клетки: старт 3, максимум 7
- Базы: старт 5, максимум 7

## Диагностика распространённых ошибок

### Connection refused
```
ERROR: Failed to connect to server: Connection refused
```
**Решение:** Убедитесь, что сервер запущен: `./bin/twserver -config config.json`

### Invalid token
```
ERROR: Unauthorized — invalid token
```
**Решение:** Ничего не нужно — клиент справляется сам: проверяет токен через
HTTP, делает re-join за новым и переподключает WebSocket. Такое бывает после
`POST /api/v1/stop`, который инвалидирует все токены.

### Stale turn
```
ERROR server rejected action message="stale turn: current turn is 5" turn=4
```
**Решение:** Действие дошло до сервера уже после того, как его ход разрешился,
поэтому ход потерян. Это строка журнала, а не сбой: цикл продолжает ждать
следующий `OBSERVATION` и никогда не отправляет повторное действие для того же
хода.

### Not enough energy
```
ERROR: Action rejected: not enough energy
```
**Решение:** Стратегия пытается действие без достаточной энергии. Используйте `pass`.

### Target outside map
```
ERROR: Action rejected: target is outside the map
```
**Решение:** Координаты за пределами карты (0..39 для 40x40). Используйте `% Width` / `% Height` для toroidal wrap-around.

## Интеграционное тестирование

Для проверки запустите сервер и подключите всех трёх клиентов одновременно:

```bash
# Терминал 1: сервер
cd twserver
./bin/twserver -config config.json

# Терминал 2: Python клиент
cd twclients/python
uv run python main.py --server http://localhost:8080 --name "PythonBot"

# Терминал 3: C# клиент
cd twclients/csharp
dotnet run -- --server http://localhost:8080 --name "CSBot"

# Терминал 4: Go клиент
cd twclients/golang
./bin/twclient --server http://localhost:8080 --name "GoBot"
```

Все три клиента должны зарегистрироваться, получать состояние игры событиями
WebSocket, отправлять действия, напечатать финальный снимок после окончания
матча и затем дождаться следующей игры.

## Структура репозитория

```
twclients/
├── README.md                    # English version
├── README.rus.md                # Русская версия (этот файл)
├── AGENTS.md                    # Правила разработки клиентов
├── python/
│   ├── README.md
│   ├── README.rus.md
│   ├── pyproject.toml
│   ├── config.json
│   ├── main.py
│   ├── client/
│   │   ├── __init__.py
│   │   ├── api.py
│   │   ├── models.py
│   │   ├── strategy.py
│   │   └── game_loop.py
│   ├── tests/
│   │   ├── __init__.py
│   │   ├── test_models.py
│   │   ├── test_strategy.py
│   │   ├── test_game_loop.py
│   │   ├── test_api.py
│   │   ├── test_config.py
│   │   └── test_main_interrupt.py
│   └── run.sh / run.cmd
├── csharp/
│   ├── README.md
│   ├── README.rus.md
│   ├── TerritoryWars.Client.csproj
│   ├── config.json
│   ├── Program.cs
│   ├── Logger.cs
│   ├── Config.cs
│   ├── Wire.cs
│   ├── ShutdownSignals.cs
│   ├── Models/
│   │   ├── Observation.cs
│   │   ├── Cell.cs
│   │   ├── PublicPlayer.cs
│   │   ├── Action.cs
│   │   ├── ActionMessage.cs
│   │   ├── JoinResponse.cs
│   │   ├── ServerEvent.cs
│   │   └── Result.cs
│   ├── Api/
│   │   ├── GameApiClient.cs
│   │   └── WebSocketConnection.cs
│   ├── Strategy/
│   │   ├── IGameStrategy.cs
│   │   └── SimpleStrategy.cs
│   ├── Game/
│   │   └── GameLoop.cs
│   ├── build.sh / build.cmd
│   ├── run.sh / run.cmd
│   └── Tests/
│       ├── TerritoryWars.Client.Tests.csproj
│       ├── StrategyTests.cs
│       ├── ConfigTests.cs
│       ├── CliArgumentTests.cs
│       ├── JoinTests.cs
│       ├── GameLoopTests.cs
│       ├── WebSocketLivenessTests.cs
│       ├── WebSocketConnectionTests.cs
│       ├── ActionSerializationTests.cs
│       ├── ModelSerializationTests.cs
│       ├── LoggerTests.cs
│       ├── ClientProcess.cs
│       ├── SignalTests.cs
│       └── ProjectHygieneTests.cs
└── golang/
    ├── README.md
    ├── README.rus.md
    ├── go.mod
    ├── go.sum
    ├── config.json
    ├── build.sh / build.cmd
    ├── run.sh / run.cmd
    ├── cmd/client/main.go
    ├── cmd/client/main_test.go
    └── internal/
        ├── api/
        │   ├── client.go
        │   ├── ws.go
        │   ├── client_test.go
        │   ├── ws_write_test.go
        │   └── ws_liveness_test.go
        ├── models/
        │   ├── models.go
        │   └── models_test.go
        ├── strategy/
        │   ├── strategy.go
        │   ├── simple.go
        │   └── simple_test.go
        ├── game/
        │   ├── loop.go
        │   └── loop_test.go
        └── config/
            ├── config.go
            └── config_test.go
```

## Совместимость

Все три клиента:
- Используют один и тот же HTTP-протокол и одну схему взаимодействия
  (спецификация — `AGENTS.md` §6.1)
- Имеют одинаковые JSON-поля и типы данных
- Работают с одним сервером без изменений
- Поддерживают кроссплатформенный запуск (Windows, Linux, macOS)
- Не требуют модификации серверной части
