# Territory Wars

Сервер пошаговой игры с одновременными действиями по контролю территории с клиентами на Python, C# и Go.

## Обзор

Territory Wars — многопользовательская игра, где игроки захватывают территорию на тороидальной сетке 40×40. Сервер написан на Go; клиенты доступны на Python, C# и Go. Студенты разрабатывают ИИ-стратегии для конкуренции друг с другом и встроенными ботами.

![Game sample](docs/preview.png)

## Быстрый старт

### Требования

- **Go 1.22+** — сервер
- **Python 3.12+** с [uv](https://github.com/astral-sh/uv) — клиент Python
- **.NET 10 SDK** — клиент C#
- **curl** — для вызовов API

### Запуск одной командой

```bash
# Сервер + все 15 клиентов, боты заполняют оставшиеся слоты (по умолчанию)
./run.sh

# Сервер + все 15 клиентов, без ботов
./run.sh --no-bots

# Сервер + боты, пропустить Go-клиентов
./run.sh --no-go

# Сервер + боты + клиенты, запустить игру после регистрации
./run.sh --force-start

# То же, но не открывать браузер
./run.sh --no-browser
```

Перед запуском скрипт собирает Go-сервер и Go-клиента (и C#-клиента через
`dotnet publish`, если доступен `dotnet`), поэтому устаревшие бинарники не
запускаются. После того как сервер ответит на `/health`, вьюер автоматически
откроется в браузере по умолчанию (`http://localhost:8080`); отключается
флагом `--no-browser`. Если на :8080 всё ещё слушает сервер из предыдущего сеанса,
скрипт завершится с ошибкой — сначала остановите его
(`kill $(pgrep -f 'twserver/bin/twserver')`): у сервера, запущенного лаунчером,
нет интерактивной консоли, и SIGINT/SIGTERM выполняют его корректную остановку
(пока консоль интерактивна — например, вкладка сервера в run.cmd, — эти сигналы
по замыслу игнорируются, а выход выполняет консольная команда `quit`).

В Windows то же самое делает `run.cmd` с идентичным числовым меню. Если
установлен Windows Terminal (`wt`), `run.cmd` перезапускает себя в новом окне
Windows Terminal: сервер и каждый клиент открываются во вкладках этого же
окна, а **активной сразу после запуска делается вкладка сервера** —
консоль сервера (промпт game over, приглашение `> `) остаётся
перед глазами. Без `wt` каждый процесс получает отдельное окно консоли.

### Ручной запуск

```bash
# Сборка и запуск сервера
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json

# Запуск клиентов в отдельных терминалах
cd ../twclients/golang && go build -o bin/twclient ./cmd/client/ && ./bin/twclient --name GoClient --config config.json
cd ../twclients/python && uv run python main.py --name PythonClient --config config.json
cd ../twclients/csharp && dotnet publish -c Release && dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name CSharpClient --config config.json --strategy simple
```

## Архитектура

```
tw/
├── run.sh                    # Скрипт запуска (Linux/macOS)
├── run.cmd                   # Скрипт запуска (Windows)
├── README.md                 # English version
├── README.rus.md             # Этот файл
├── twserver/                 # Go-сервер игры
│   ├── README.md
│   ├── README.rus.md
│   ├── build.sh / build.cmd      # Скрипты сборки
│   ├── run.sh / run.cmd          # Запуск сервера отдельно
│   ├── config.json           # Конфиг сервера (боты, лимиты, размер карты)
│   ├── cmd/server/main.go    # Точка входа
│   ├── internal/
│   │   ├── server/           # HTTP-хендлеры, WebSocket, Round Manager, загрузка конфига
│   │   └── game/             # Игровой движок (состояние, действия, разрешение)
│   └── bin/twserver            # Собранный бинарник
└── twclients/                # Внешние клиенты игры
    ├── README.md
    ├── README.rus.md
    ├── golang/               # Go-клиент
    │   ├── README.md
    │   ├── README.rus.md
    │   ├── build.sh / build.cmd  # Скрипты сборки
    │   ├── run.sh / run.cmd      # Скрипты запуска клиента
    │   ├── cmd/client/main.go
    │   ├── internal/
    │   └── config.json
    ├── python/               # Python-клиент
    │   ├── README.md
    │   ├── README.rus.md
    │   ├── run.sh / run.cmd      # Скрипты запуска клиента
    │   ├── main.py
    │   ├── client/
    │   │   ├── api.py
    │   │   ├── models.py
    │   │   ├── strategy.py
    │   │   └── game_loop.py
    │   ├── pyproject.toml
    │   └── config.json
    └── csharp/               # C#-клиент
        ├── README.md
        ├── README.rus.md
        ├── build.sh / build.cmd  # Скрипты сборки
        ├── run.sh / run.cmd      # Скрипты запуска клиента
        ├── Program.cs
        ├── TerritoryWars.Client.csproj
        ├── Api/
        ├── Game/
        ├── Models/
        ├── Strategy/
        └── config.json
```

## Игровая механика

### Карта

- **Размер:** 40 × 40
- **Тороидальная:** координаты wrap-around через `% Width` и `% Height`
- **30 позиций спавна** (до max_players)
- **Типы клеток:** `base` (база), `normal` (обычная), `resource` (ресурсная)

### Действия

| Действие | Стоимость | Цель | Описание |
|----------|-----------|------|----------|
| `expand` | 1 энергия | Нейтральная клетка | Захватить соседнюю нейтральную клетку |
| `attack` | 2 энергии | Вражеская клетка | Атаковать соседнюю вражескую клетку |
| `fortify` | 2 энергии | Своя клетка | Укрепить свою клетку (+2 здоровья, макс 7) |
| `pass` | 0 | — | Пропустить ход |

### Правила

- Каждый игрок начинает с **5 энергии** и одной **базы**
- **Одно действие за ход**
- Все действия разрешаются **на границе раунда**, применяются в ротируемом порядке игроков
- Пропущенное действие становится `pass` по таймауту
- Матч заканчивается после **MAX_TURNS** (по умолчанию 200)

### Энергия и здоровье

- Энергия: старт 5, +1 за ход (больше с ресурсными клетками), макс 20
- Здоровье клеток: обычные стартуют с 3, базы с 5, макс 7

## API

### Эндпоинты

| Метод | Путь | Описание |
|-------|------|----------|
| `GET` | `/health` | Проверка здоровья |
| `POST` | `/api/v1/join` | Регистрация игрока (`{"name":"..."}`) |
| `GET` | `/api/v1/state` | Получить наблюдение (`Authorization: Bearer TOKEN`) |
| `GET` | `/api/v1/leaderboard` | Получить таблицу лидеров и статус игры |
| `GET` | `/api/v1/results` | Получить финальные результаты (после окончания) |
| `POST` | `/api/v1/start` | Запустить игру |
| `POST` | `/api/v1/stop` | Остановить игру, сбросить состояние, отключить всех клиентов |
| `POST` | `/api/v1/pause` | Поставить игру на паузу (остановить обработку ходов) |
| `POST` | `/api/v1/resume` | Продолжить игру (возобновить обработку ходов) |
| `POST` | `/api/v1/remove` | Отключить зарегистрированного клиента и отменить его регистрацию (`{"player_id":"pNN"}`, только до старта игры; имя резервируется до `stop`) |

Управляющие эндпоинты (`start`/`stop`/`pause`/`resume`/`remove`) доступны только с
localhost: запрос с любого другого адреса получает `403 forbidden — console
commands allowed from localhost only`.

### WebSocket

```
ws://localhost:8080/ws?token=ВАШ_ТОКЕН
```

События: `CONNECTED`, `OBSERVATION`, `ACTION_ACCEPTED`, `TURN_RESOLVED`, `GAME_OVER`, `ERROR`, `STILL_ALIVE`

Формат действия:
```json
{
  "type": "ACTION",
  "turn": 0,
  "actions": [{"type": "expand", "target": {"x": 20, "y": 4}}]
}
```

## Запуск нескольких клиентов

### С помощью `run.sh`

```bash
./run.sh              # Сервер + все 15 клиентов (+ боты заполняют остаток)
./run.sh --no-bots    # Сервер + 15 клиентов (без ботов)
./run.sh --no-go      # Пропустить Go-клиентов
./run.sh --no-python  # Пропустить Python-клиентов
./run.sh --no-csharp  # Пропустить C#-клиентов
./run.sh --force-start # Запустить игру после регистрации клиентов
./run.sh --no-browser  # Не открывать вьюер в браузере по умолчанию
```

При старте игры сервер заполняет оставшиеся слоты встроенными ботами —
по одному на свободный слот (`max_players − зарегистрированные_клиенты`;
количество ботов не является отдельным параметром конфигурации). При
значении по умолчанию `max_players: 30` и 15 клиентах это 15 ботов.

### Ручной запуск (по 5 копий каждого)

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

## Интерактивная консоль

`run.sh` (и `run.cmd` в Windows — меню идентично) предоставляет
интерактивную консоль после запуска всех процессов:

```
=== Server Console ===
  1) start  — запустить игру
  2) stop   — остановить игру
  3) pause  — поставить на паузу
  4) resume — продолжить игру
  5) state  — показать состояние игры (viewer snapshot)
  6) leaderboard — показать таблицу лидеров
  q) quit   — остановить все процессы
```

Команды отправляются через REST API к серверу.

## Viewer

Реалтайм-вьюер карты: `http://localhost:8080/viewer`

Использует Server-Sent Events (SSE) на `/api/v1/viewer/events`.

Поле `Status` показывает фазу матча от сервера: `Waiting`, `Playing`,
`Paused`, `Stopped`.

При загрузке с `localhost` / `127.0.0.1` / `[::1]` на странице появляются
кнопки управления матчем: одна кнопка действия (`▶` start, `⏸` pause,
`⏯` resume — команда зависит от фазы матча) и кнопка стоп (`⏹`, а после
штатного завершения матча, пока его не закрыли, — `↻`: нажатие возвращает
сервер в режим ожидания). Они вызывают консольные эндпоинты `/api/v1/start`,
`/api/v1/pause`, `/api/v1/resume`, `/api/v1/stop` — они принимаются только с
localhost. В фазе ожидания рядом с каждым зарегистрированным не-ботом в списке
участников появляется крестик `✕` — `POST /api/v1/remove` для этого клиента:
он отключает клиента и отменяет его регистрацию; после старта матча сервер
отказывает (`409`). Удаление также резервирует имя клиента до полного
перезапуска матча (`stop`): перерегистрироваться под ним нельзя — `/join`
отвечает фатальным `409`.

## Боты

Сервер автоматически создаёт ботов при `bots_enabled: true` в `twserver/config.json`. Боты создаются с ротацией стратегий и уникальными seed (base=42). Список агентов пересобирается на каждом старте матча, поэтому каждый матч начинается со свежими RNG-потоками. Размер поля клампится движком: `width`/`height` вне диапазона 10…100 приводятся к границе (полная карта передаётся по WebSocket одним кадром).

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
  "bot_decision_timeout": "5s",
  "bot_seed": 42,
  "viewer_update_interval": "5s"
}
```

Поддерживаемые стратегии: `simple`, `aggressive`, `defensive`, `expansion`, `random`.

## Написание собственной стратегии

### Python

```python
from client.strategy import IGameStrategy
from client.models import Action, Observation

class MyStrategy(IGameStrategy):
    def decide(self, observation: Observation) -> Action:
        # Ваш алгоритм здесь
        return Action(type="expand", target=...)
```

### C#

```csharp
using TerritoryWars.Models;
using TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        return new Action { Type = "expand", Target = new Point { X = 10, Y = 10 } };
    }
}
```

### Go

```go
package strategy

import "twclient/internal/models"

type MyStrategy struct{}

func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    return &models.Action{Type: "expand", Target: &models.Point{X: 10, Y: 10}}
}
```

## Диагностика

| Ошибка | Решение |
|--------|---------|
| `Connection refused` | Сервер не запущен: `./bin/twserver -config config.json` |
| `401 Unauthorized` | Токен истёк — ничего делать не нужно: клиент сам это замечает, re-join за новым токеном и переподключение WebSocket (twclients/README.md). |
| `Stale turn` | Клиент слишком медленный. Нормально при нагрузке. |
| `Not enough energy` | Стратегия пытается действие без энергии. Используйте `pass`. |
| `Target outside map` | Координаты вне границ. Используйте `% Width` / `% Height` для wrap-around. |

## Логи

- Сервер: `logs/server.log` (поле `logs_dir` в `config.json`; относительный
  `logs_dir` разрешается относительно каталога конфиг-файла — api-spec §15, —
  поэтому со штатным `twserver/config.json` файл лежит в `twserver/logs/server.log`)
- Клиенты: stdout + log file (`logs_dir/player_name.log`)

Чтобы изменить папку логов, установите `logs_dir` в `config.json`:
```json
{ "logs_dir": "logs" }
```

## Совместимость

- Все клиенты используют один HTTP-протокол и JSON-контракт
- Кроссплатформенный запуск: Windows, Linux, macOS
- Новые клиенты не требуют модификации сервера
