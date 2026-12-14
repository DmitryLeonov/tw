# Territory Wars Go Client

Go-клиент для сервера игры Territory Wars. Этот клиент подключается к серверу, регистрирует игрока и играет в игру с помощью настраиваемой стратегии.

## Назначение

Этот клиент демонстрирует взаимодействие с игровым сервером Territory Wars на Go. Он обрабатывает:

- **Регистрация игрока** через HTTP POST на `/api/v1/join`
- **Состояние игры и действия** по WebSocket (`websocket_url` из join-ответа):
  сервер присылает события `OBSERVATION`, клиент пишет действия в тот же сокет
- **Снимки состояния** через HTTP GET на `/api/v1/state` — только для
  восстановления, при молчании событийного потока и для финального снимка
- **Запросы таблицы лидеров** через HTTP GET на `/api/v1/leaderboard`
- **Корректное завершение** при SIGINT/SIGTERM (код выхода 0; реальные ошибки — 1)

## Архитектура

```
┌─────────────────────────────────────────────────┐
│                  cmd/client                     │
│  Точка входа: парсинг флагов, загрузка конфига, │
│  обработка сигналов, оркестрация игрового цикла  │
├─────────────────────────────────────────────────┤
│              internal/config                    │
│  Загрузка JSON-конфига с настройками по умолчанию│
│  и переопределением через CLI-флаги              │
├─────────────────────────────────────────────────┤
│               internal/models                   │
│  Типы данных: Observation, Action, Cell,        │
│  PublicPlayer, ActionMessage, JoinResponse,     │
│  Event                                          │
├─────────────────────────────────────────────────┤
│  internal/api                                   │
│  HTTP-клиент (join / state / leaderboard) и     │
│  WebSocket: read-pump событий + действия        │
├─────────────────────────────────────────────────┤
│             internal/strategy                   │
│  Интерфейс стратегии + SimpleStrategy           │
│  (эвристики expand, attack, fortify, pass)      │
├─────────────────────────────────────────────────┤
│               internal/game                     │
│  Игровой цикл: connect → observe → decide →     │
│  submit → повтор до конца игры                  │
└─────────────────────────────────────────────────┘
```

### Как клиент общается с сервером

WebSocket — канал состояния и канал действий; HTTP нужен для `join`, снимка
состояния и `leaderboard`.

1. `POST /api/v1/join` → player id, токен, `websocket_url`.
2. Подключение WebSocket (`/ws?token=…`) → сервер сразу присылает
   `CONNECTED` + `OBSERVATION`, а после каждого разрешённого хода —
   `TURN_RESOLVED` + `OBSERVATION`.
3. Цикл играет тот ход, который только что увидел: `strategy.Decide(obs)` →
   `conn.SubmitAction(msg)` в тот же сокет.
4. Следующий ход играется, когда пришёл `OBSERVATION` с номером больше уже
   сыгранного. `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` и `ERROR` —
   обычные события, а не сигналы хода; `OBSERVATION` уже сыгранного хода
   игнорируется — второе действие для того же хода клиент не отправляет.
5. Если событийный поток молчит 10 с, клиент берёт ровно один снимок
   `GET /api/v1/state`: ход новее — ожидание закончено, ход прежний — матч на
   паузе (ждём дальше), запрос не удался — соединение полутяжёлое, работает
   recovery-тропа. Отсчёт в 10 с перезапускается любым событием, включая
   heartbeat `STILL_ALIVE`, поэтому матч на паузе с живым потоком снимок не
   берёт вовсе.
6. При естественном конце матча последний `OBSERVATION` уже несёт
   `game_over: true` и финальное состояние. Событие `GAME_OVER` полезной нагрузки
   не несёт, поэтому если клиент узнаёт о конце из него, финальный снимок
   читается через HTTP. После этого клиент ждёт следующую игру, а не выходит.

Та же схема реализована в эталонных клиентах на Python и C#
(`twclients/AGENTS.md` §6.1).

### Ответственность компонентов

| Пакет | Ответственность |
|-------|-----------------|
| `cmd/client` | CLI-точка входа, загрузка конфига, обработка сигналов |
| `config` | Парсинг JSON-конфига с настройками по умолчанию |
| `models` | JSON-сериализуемые игровые типы данных |
| `api` | HTTP-запросы (join / state / leaderboard) и WebSocket-канал событий |
| `strategy` | Логика принятия решений (плагиновая) |
| `game` | Оркестрация основного игрового цикла |

## Установка

### Требования

- **Go 1.22+** ([скачать](https://go.dev/dl/))
- Запущенный игровой сервер Territory Wars

### Настройка

```bash
# Клонируйте или скопируйте клиент в рабочую область
cd twclients/golang

# Скачайте зависимости
go mod tidy

# Соберите клиент
go build -o bin/twclient ./cmd/client/

# Запустите его
./bin/twclient
```

## Использование

### Базовое использование

```bash
# Использовать конфиг по умолчанию (config.json)
./bin/twclient

# Указать URL сервера
./bin/twclient --server http://127.0.0.1:8080

# Указать имя игрока
./bin/twclient --name MyBot

# Указать файл конфига
./bin/twclient --config my-config.json

# Установить уровень логирования
./bin/twclient --log-level DEBUG
```

### Все флаги

```
./bin/twclient --help

Usage of client:
  -config string
    	Путь к JSON-файлу конфига (default "config.json")
  -log-level string
    	Уровень логирования: DEBUG, INFO, WARN, WARNING, ERROR
  -name string
    	Имя игрока
  -server string
    	URL игрового сервера (например, http://localhost:8080)
```

Текст печатает стандартный пакет `flag`, поэтому в нём одиночные дефисы;
пакет одинаково принимает `-name` и `--name`, в примерах выше использована
форма с двойным дефисом.

`run.sh` / `run.cmd` запускают собранный бинарник (собрать — `build.sh` /
`build.cmd`) и принимают тот же набор опций: `--name`, `--config`, `--log-level`;
неизвестная опция — ошибка с подсказкой Usage.

### Использование файла конфига

Отредактируйте `config.json`:

```json
{
  "server": "http://127.0.0.1:8080",
  "player_name": "MyAwesomeBot",
  "http_timeout": 10,
  "log_level": "INFO",
  "logs_dir": "logs",
  "strategy": "simple",
  "max_retries": 10
}
```

В поставляемом `config.json` указан явный `127.0.0.1` вместо `localhost`:
в некоторых окружениях (например, WSL2 с пробросом localhost) `localhost`
резолвится сначала в `::1`, и попытка соединения зависает вместо отката
на IPv4. Встроенное значение по умолчанию — тоже `http://127.0.0.1:8080`.

## Конфигурация

### Параметры config.json

| Поле | Тип | По умолчанию | Описание |
|------|-----|--------------|----------|
| `server` | string | `http://127.0.0.1:8080` | URL игрового сервера |
| `player_name` | string | `StudentBot` | Отображаемое имя игрока |
| `http_timeout` | int | `10` | Таймаут HTTP-запроса и WebSocket-хендшейка в секундах |
| `log_level` | string | `INFO` | Уровень логирования: DEBUG, INFO, WARN, WARNING, ERROR (`WARN` = `WARNING`; неизвестное значение → INFO с предупреждением в логе) |
| `logs_dir` | string | `""` (без файла) | Каталог для `logs_dir/имя_игрока.log` |
| `strategy` | string | `simple` | Используемая стратегия (сейчас: `simple`) |
| `max_retries` | int | `10` | Максимум переподключений WebSocket перед завершением клиента |

Отсутствующий файл конфигурации — не ошибка: клиент стартует со значений по
умолчанию из таблицы и пишет в лог предупреждение с указанием пути. Файл,
который не является корректным JSON, — ошибка запуска: `Error loading config:
...` в stderr и код выхода 1. Значение ключа не своего типа (число, записанное
строкой, как `"http_timeout": "10"`) фатальным не является: такой ключ получает
значение по умолчанию, остальные ключи читаются как обычно, а клиент пишет в
лог предупреждение с именем ключа.

### Приоритет CLI-флагов

Флаги командной строки переопределяют значения из файла конфига:

```bash
# Это переопределит player_name из config.json
./bin/twclient --name OverrideName --log-level DEBUG
```

## Как написать собственную стратегию

### Интерфейс стратегии

Все стратегии реализуют этот интерфейс:

```go
package strategy

import "twclient/internal/models"

type Strategy interface {
    Decide(observation *models.Observation) *models.Action
}
```

### Пошаговое: создание новой стратегии

1. **Создайте новый файл** в `internal/strategy/`:

```go
// internal/strategy/my_strategy.go
package strategy

import (
    "log/slog"
    "twclient/internal/models"
)

type MyStrategy struct{}

func NewMyStrategy(logger *slog.Logger) *MyStrategy {
    return &MyStrategy{}
}

func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    // Ваша логика здесь
    return nil // nil означает "pass"
}
```

2. **Проанализируйте наблюдение**:

```go
func (s *MyStrategy) Decide(obs *models.Observation) *models.Action {
    playerID := obs.PlayerID

    // Индекс карты по координатам — поиск соседа тогда стоит O(1).
    cellsByCoord := make(map[[2]int]*models.Cell, len(obs.Cells))
    for i := range obs.Cells {
        c := &obs.Cells[i]
        cellsByCoord[[2]int{c.X, c.Y}] = c
    }

    // Движок отклоняет цели expand/attack, не смежные по вертикали/
    // горизонтали с вашей территорией ("target must be adjacent to your
    // territory"), поэтому сканируем соседей своих клеток, а не всю
    // карту. Карта тороидальная — координаты заворачиваются, отсюда
    // % Width и % Height.
    deltas := [4][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}}

    // Expand в первую нейтральную клетку, смежную с вашей территорией.
    for _, cell := range obs.Cells {
        if cell.Owner != playerID {
            continue
        }
        for _, d := range deltas {
            nx := (cell.X + d[0] + obs.Width) % obs.Width
            ny := (cell.Y + d[1] + obs.Height) % obs.Height
            target := cellsByCoord[[2]int{nx, ny}]
            if target != nil && target.Owner == "" && obs.Energy >= 1 {
                return &models.Action{
                    Type:   "expand",
                    Target: &models.Point{X: nx, Y: ny},
                }
            }
        }
    }

    // Атакуем первую слабую вражескую клетку, смежную с территорией.
    for _, cell := range obs.Cells {
        if cell.Owner != playerID {
            continue
        }
        for _, d := range deltas {
            nx := (cell.X + d[0] + obs.Width) % obs.Width
            ny := (cell.Y + d[1] + obs.Height) % obs.Height
            target := cellsByCoord[[2]int{nx, ny}]
            if target != nil && target.Owner != "" && target.Owner != playerID &&
                target.Health <= 2 && obs.Energy >= 2 {
                return &models.Action{
                    Type:   "attack",
                    Target: &models.Point{X: nx, Y: ny},
                }
            }
        }
    }

    // Нечего делать
    return nil
}
```

3. **Зарегистрируйте стратегию** в `cmd/client/main.go`:

```go
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
    switch strings.ToLower(strategyName) {
    case "simple":
        return strategy.NewSimpleStrategy(logger), nil
    case "my_strategy":
        return NewMyStrategy(logger), nil
    default:
        return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
    }
}
```

Неизвестное имя стратегии — фатальная ошибка: `createStrategy` возвращает
ошибку, клиент завершается с кодом 1. Отката на `simple` нет — клиент не должен
играть алгоритм, который не был указан в конфигурации.

4. **Обновите конфиг**:

```json
{
  "strategy": "my_strategy"
}
```

### Справочник типов действий

| Действие | Стоимость энергии | Требуется цель | Описание |
|----------|-------------------|----------------|----------|
| `expand` | 1 | Да (нейтральная клетка) | Захватить нейтральную клетку рядом с вашей территорией |
| `attack` | 2 | Да (вражеская клетка) | Атаковать вражескую клетку рядом с вашей территорией |
| `fortify` | 2 | Да (ваша клетка) | Увеличить здоровье вашей клетки (макс 7) |
| `pass` | 0 | Нет | Пропустить ход |

### Ключевые игровые механики

- **Энергия**: старт 5, увеличивается на 1 за ход (больше с ресурсными клетками), макс 20
- **Здоровье клеток**: старт 3 для обычных, 5 для баз, макс 7
- **Соседство**: цель должна быть соседней (вверх/вниз/влево/вправо) к вашей территории
- **Лимит ходов**: по умолчанию 200
- **Очки**: +1 за expand, +3 за attack (завоевание), -2 за атакованного владельца клетки (счёт жертвы клампится на 0 и не уходит в минус)
- **Тороидальная карта**: координаты wrap-around через `% Width` и `% Height`

## Диагностика

### Connection refused

```
level=INFO  msg="registering player" name=Tester http_timeout=10s
level=ERROR msg="failed to join game" error="join request failed: Post \"http://localhost:8080/api/v1/join\": dial tcp 127.0.0.1:8080: connect: connection refused"
```

Каждая строка клиента — запись текстового обработчика `log/slog`, поэтому в
настоящем логе перед ней стоит ещё и метка `time=…`; в примерах ниже она
опущена. Клиент завершается с кодом 1.

**Решение:** Убедитесь, что сервер запущен:

```bash
cd twserver
go build -o bin/twserver ./cmd/server/
./bin/twserver -config config.json
```

### Unauthorized Error

```
level=WARN msg="connection lost, will reconnect" error="websocket: close 1005 (no status)"
level=INFO msg="state check failed, re-joining game with fresh token" error="unauthorized: check your token"
level=INFO msg="re-joined game" player_id=p02
```

**Решение:** Токен был инвалидирован (сервер делает это при `StopGame`). Клиент
справляется сам: неудачное чтение состояния считается потерей соединения,
поэтому он делает re-join ради нового токена и переподключает WebSocket.
Перезапуск нужен только если отказал сам `join` — `match is full`,
`already registered`, `game already started`; такие ответы клиент считает
фатальными и завершается с кодом выхода 1. Ctrl+C и исчерпанный бюджет
реконнектов — противоположный случай: штатный выход с кодом 0.

### Stale Turn Error

```
level=ERROR msg="server rejected action" message="stale turn: current turn is 5" turn=4
```

**Решение:** Сервер отклонил действие, потому что ход уже сменился. Действия
отправляются по WebSocket, поэтому такое отклонение приходит как WebSocket-событие
`ERROR`. Клиент пишет его в лог и ждёт `OBSERVATION` следующего хода — второе
действие для уже сыгранного хода он не отправляет, движок отверг бы его ошибкой
`action already submitted for this turn`. При высокой задержке это нормальная
ситуация.

### Strategy Not Found

```
level=ERROR msg="invalid configuration" error="unknown strategy \"my-strat\" (available: \"simple\")"
```

**Решение:** Проверьте поле `strategy` в `config.json`. Сейчас поддерживается:
`simple`. Клиент не откатывается на другую стратегию — он пишет ошибку и
завершается с кодом 1, потому что молчаливая игра чужим алгоритмом скрывает
ошибку конфигурации. Зарегистрируйте стратегию в `createStrategy`
(см. «Добавление своей стратегии»).

### High Memory Usage

Клиент загружает всё состояние игры (все клетки) в память каждый ход. Для карты 40×40 это 1600 клеток на наблюдение, что ничтожно. Если видите проблемы, проверьте утечки горутин в пользовательских стратегиях.

### Отладка

Запустите с `--log-level DEBUG` для подробного вывода:

```bash
./bin/twclient --log-level DEBUG
```

Это показывает каждое решение, отправку действия и разрешение хода.

## Лицензия

Этот клиент является частью проекта Territory Wars.
