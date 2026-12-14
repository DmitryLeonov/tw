# Territory Wars C# Client

C#-клиент для игрового сервера Territory Wars, реализующий ИИ-бота, играющего в пошаговую игру контроля территории.

## Назначение

Этот клиент подключается к игровому серверу Territory Wars, получает состояние
игры событиями WebSocket и отправляет стратегические действия через тот же
сокет. Он демонстрирует, как построить ИИ-агента для игры на C# и .NET 10.

## Архитектура

```
┌─────────────────────────────────────────────────┐
│                   Program.cs                    │
│  Точка входа: CLI, конфиг, регистрация, Ctrl+C  │
├─────────────────────────────────────────────────┤
│                   GameLoop.cs                   │
│  observe → decide → submit → ожидание следующего│
│  OBSERVATION; при молчании — один HTTP-срез     │
├───────────────┬─────────────────────────────────┤
│ Api/          │ Strategy/                       │
│ GameApiClient │ IGameStrategy (интерфейс)       │
│  (HTTP)       │ SimpleStrategy (по умолч.)      │
│ WebSocket     │                                 │
│ Connection    │                                 │
├───────────────┴─────────────────────────────────┤
│                     Models/                     │
│  Observation, Cell, PublicPlayer, Action и др.  │
├─────────────────────────────────────────────────┤
│                     Tests/                      │
│  xUnit-проект — dotnet test Tests/              │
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
   `conn.SubmitActionAsync(message)` в тот же сокет.
4. Следующий ход играется, когда пришёл `OBSERVATION` с номером больше уже
   сыгранного. `STILL_ALIVE`, `ACTION_ACCEPTED`, `TURN_RESOLVED` и `ERROR` —
   обычные события, а не сигналы хода; `OBSERVATION` уже сыгранного хода
   игнорируется — второе действие для того же хода клиент не отправляет.
5. Если событийный поток молчит 10 с, клиент берёт ровно один снимок
   `GET /api/v1/state`: ход новее — ожидание закончено, ход прежний — матч на
   паузе (ждём дальше), запрос не удался — соединение полутяжёлое, работает
   recovery-тропа.
6. При естественном конце матча последний `OBSERVATION` уже несёт
   `game_over: true` и финальное состояние. Событие `GAME_OVER` полезной нагрузки
   не несёт, поэтому если клиент узнаёт о конце из него, финальный снимок
   читается через HTTP. После этого клиент ждёт следующую игру, а не выходит.

Та же схема реализована в эталонных клиентах на Go и Python
(`twclients/AGENTS.md` §6.1).

### Ключевые компоненты

- **Program.cs** — Точка входа. Парсит аргументы CLI, строит конфигурацию, регистрирует игрока и запускает игровой цикл с обработкой Ctrl+C; WebSocket принадлежит циклу.
- **GameLoop.cs** — Основной игровой цикл. Ждёт `OBSERVATION` нового хода, делегирует решение стратегии, отправляет действие через WebSocket, переподключается при потере соединения и после конца матча ждёт следующую игру.
- **GameApiClient.cs** — HTTP-клиент: регистрация (`join`), снимок состояния, таблица лидеров. Действия по HTTP не отправляются.
- **WebSocketConnection.cs** — WebSocket-соединение: read-pump раскодирует события сервера в ограниченный канал (64 события, старейшие сбрасываются), дедлайн на каждое чтение замечает молчаливого пира; `SubmitActionAsync` пишет действия в тот же сокет.
- **Logger.cs** — Двойной вывод: каждая строка журнала идёт в консоль и, если задан `LogsDir`, в `logs_dir/имя_игрока.log`.
- **IGameStrategy.cs** — Интерфейс стратегии. Определяет, как бот принимает решение о действии каждый ход.
- **SimpleStrategy.cs** — Стратегия по умолчанию: оборонительный режим при здоровье слабойшей клетки ≤ 3 (fortify → expand → pass), иначе attack → expand → fortify → pass.
- **Models/** — Классы данных, соответствующие JSON-контракту сервера.
- **Tests/** — Юнит-тесты логики стратегии. Отдельный xUnit-проект
  (`Tests/TerritoryWars.Client.Tests.csproj`, ProjectReference на основной проект);
  запуск: `dotnet test Tests/`. Основной проект исключает `Tests/**` из своей сборки.

## Установка

### Требования

- [.NET 10 SDK](https://dotnet.microsoft.com/download/dotnet/10.0) (10.0.0 или новее)
- `dotnet` в PATH (например, `/opt/dotnet`)

### Сборка

```bash
cd twclients/csharp
dotnet restore
dotnet publish --configuration Release
```

Вывод: `bin/Release/net10.0/publish/TerritoryWars.Client.dll`

### Запуск

```bash
# Использовать конфиг по умолчанию (StudentBot на 127.0.0.1:8080)
dotnet run

# Переопределить URL сервера и имя игрока
dotnet run -- --server http://127.0.0.1:8080 --name MyBot

# Использовать конкретный файл конфига
dotnet run -- --config config.json

# Указать стратегию
dotnet run -- --strategy Simple
```

`run.sh` / `run.cmd` запускают опубликованный DLL (собрать его — `build.sh` /
`build.cmd`) и принимают один и тот же набор опций: `--name`, `--config`,
`--strategy`; неизвестная опция — ошибка с подсказкой Usage.

### Запуск всех клиентов (Go + Python + C#)

```bash
# Пути относительно корня репозитория. Если uv/dotnet не в PATH,
# добавьте их заранее (расположение зависит от окружения).

# Go-клиенты
cd twclients/golang
for i in 1 2 3 4 5; do
  nohup ./bin/twclient --name "GoClient$i" &
done

# Python-клиенты
cd ../python
for i in 1 2 3 4 5; do
  nohup uv run python main.py --name "PythonClient$i" &
done

# C#-клиенты
cd ../csharp
for i in 1 2 3 4 5; do
  nohup dotnet exec bin/Release/net10.0/publish/TerritoryWars.Client.dll --name "CSharpClient$i" --strategy simple &
done
```

## Примеры использования

### Базовое использование

```bash
dotnet run -- --server http://127.0.0.1:8080 --name TerritoryBot
```

### С файлом конфигурации

1. Отредактируйте `config.json`:

```json
{
  "ServerUrl": "http://game-server.example.com:8080",
  "PlayerName": "MyAwesomeBot",
  "HttpTimeoutSeconds": 15,
  "MaxRetries": 10,
  "LogsDir": "logs",
  "Strategy": "Simple"
}
```

2. Запуск:

```bash
dotnet run -- --config config.json
```

### Аргументы командной строки

| Аргумент | Описание | По умолчанию |
|----------|----------|--------------|
| `--server` | URL HTTP-сервера игры | `http://127.0.0.1:8080` |
| `--name` | Имя игрока для регистрации | `StudentBot` |
| `--config` | Путь к JSON-файлу конфигурации | `config.json` |
| `--strategy` | Используемая реализация стратегии | `Simple` |

## Конфигурация

### config.json

| Ключ | Тип | Описание | По умолчанию |
|------|-----|----------|--------------|
| `ServerUrl` | string | Базовый URL игрового сервера | `http://127.0.0.1:8080` |
| `PlayerName` | string | Отображаемое имя вашего бота | `StudentBot` |
| `HttpTimeoutSeconds` | int | Таймаут HTTP-запроса в секундах | `10` |
| `MaxRetries` | int | Максимум переподключений WebSocket перед завершением | `10` |
| `LogsDir` | string | Каталог для `LogsDir/PlayerName.log`; пусто — только консоль | `""` |
| `Strategy` | string | Используемая стратегия (`Simple`) | `Simple` |

В поставляемом `config.json` значение `ServerUrl` — `http://127.0.0.1:8080`,
а не `http://localhost:8080`: в некоторых окружениях (например, WSL2 с пробросом
localhost) `localhost` резолвится сначала в `::1`, и попытка соединения зависает
вместо отката на IPv4. Встроенное значение по умолчанию — тоже
`http://127.0.0.1:8080`.

Примечание: уровня логирования в C#-клиенте нет — все сообщения пишутся в консоль и в файл журнала.

Файл конфигурации необязателен: если путь из `--config` не существует, клиент
остаётся на значениях по умолчанию из таблицы и пишет строку `[CONFIG] Warning`
в журнал. Файл, который не является корректным JSON, — ошибка запуска:
`[CONFIG] Error loading config: ...` в stderr и код выхода 1, как в Go-клиенте.

Значение ключа, которое нельзя использовать, фатальным не является: ключ
получает значение по умолчанию, остальные ключи читаются как обычно, а клиент
пишет в журнал строку `[CONFIG] Warning` с именем ключа. Так обрабатываются
неположительные (`0`, `-1`) и дробные (`2.5`, `10.0`) числа, а пустые или
состоящие из пробелов строковые значения (`ServerUrl`, `PlayerName`,
`Strategy`) заменяются default. Число, записанное строкой (`"HttpTimeoutSeconds": "10"`),
у C# исправно читается — в отличие от Go, где такой ключ получает default:
конфигурационный стек .NET хранит значения как строки, поэтому разницы между
`10` и `"10"` он не видит.

Относительный путь из `--config` разрешается относительно текущего каталога —
того же, что у Go и Python-клиентов. Путь разрешается один раз, поэтому
применённые настройки и предупреждение о ненайденном файле всегда описывают один
и тот же файл: раньше JSON-источник искал файл рядом с исполняемым (куда проект
копирует свою версию `config.json`), а предупреждение — в текущем каталоге, и
относительный путь применялся молча.

### Переменные окружения

Клиент не читает переменные окружения (AGENTS §11.4, решение пользователя от
14.12.2026). Сценарий env-переопределения (контейнеры, systemd, `PORT` у PaaS)
реален для сервера, а не для клиентских процессов на машинах студентов, и
Go/Python-клиенты env не читали никогда — каналы конфигурации только два:
`config.json` и флаги выше. (Сервер переменные читает: `PORT`, `MAX_PLAYERS`,
`MAX_TURNS`, `TURN_DELAY_SECONDS` — см. корневой README и docs/architecture.md §6.)

## Как написать собственную стратегию

### Шаг 1: Реализуйте IGameStrategy

Создайте новый класс в папке `Strategy/`, реализующий `IGameStrategy`:

```csharp
using TerritoryWars.Models;
using TerritoryWars.Strategy;

namespace TerritoryWars.Strategy;

public class MyStrategy : IGameStrategy
{
    public Action Decide(Observation observation)
    {
        var owned = observation.Cells
            .Where(c => c.Owner == observation.PlayerId)
            .ToList();
        if (owned.Count == 0)
            return new Action { Type = "pass" };

        // Expand в нейтральную территорию, затем атака, затем fortify
        foreach (var cell in owned)
        {
            foreach (var neighbor in GetNeighbors(cell, observation.Width, observation.Height))
            {
                var target = observation.Cells.FirstOrDefault(c => c.X == neighbor.X && c.Y == neighbor.Y);
                if (target != null && target.Owner == "" && observation.Energy >= 1)
                {
                    return new Action
                    {
                        Type = "expand",
                        Target = new Point { X = neighbor.X, Y = neighbor.Y }
                    };
                }
            }
        }

        return new Action { Type = "pass" };
    }

    private static IEnumerable<Point> GetNeighbors(Cell cell, int width, int height)
    {
        yield return new Point { X = (cell.X - 1 + width) % width, Y = cell.Y };
        yield return new Point { X = (cell.X + 1 + width) % width, Y = cell.Y };
        yield return new Point { X = cell.X, Y = (cell.Y - 1 + height) % height };
        yield return new Point { X = cell.X, Y = (cell.Y + 1 + height) % height };
    }
}
```

### Шаг 2: Зарегистрируйте стратегию

В `Program.cs` добавьте стратегию в switch-выражение:

```csharp
IGameStrategy strategy = strategyName.ToLower() switch
{
    "simple" => new SimpleStrategy(),
    "my_strategy" => new MyStrategy(),
    _ => throw new ArgumentException($"Unknown strategy: {strategyName}. Supported: Simple")
};
```

### Шаг 3: Запустите со своей стратегией

Ключ switch сопоставляется без учёта регистра, используйте ключ регистрации:

```bash
dotnet run -- --strategy my_strategy
```

## Справочник игровой механики

### Типы действий

| Действие | Описание | Стоимость энергии |
|----------|----------|-------------------|
| `expand` | Захватить нейтральную клетку рядом с вашей | 1 |
| `attack` | Атаковать вражескую клетку рядом с вашей | 2 |
| `fortify` | Укрепить одну из своих клеток | 2 |
| `pass` | Пропустить ход | 0 |

### Типы клеток

| Тип | Описание |
|-----|----------|
| `base` | Стартовая позиция, высокое здоровье |
| `normal` | Обычная клетка территории |
| `resource` | Ресурсная клетка (отмечена визуально) |

### Правила перемещения

- Действия могут нацеливаться только на клетки, **соседние** (Манхэттенское расстояние = 1) к вашим клеткам.
- Карта **тороидальная** — координаты wrap-around через `% Width` и `% Height`.
- Вам нужна достаточная **энергия** для выполнения действий.
- Каждый ход вы отправляете **одно действие**.

## Диагностика

### Connection Refused

```
[AUTH] Registration failed: Connection refused (localhost:8080)
```

Клиент сначала регистрируется по HTTP и только потом открывает WebSocket,
поэтому при незапущенном сервере падает `join`.

- Убедитесь, что сервер запущен: `curl http://127.0.0.1:8080/health`
- Проверьте `ServerUrl` в конфиге на соответствие адресу сервера.
- Убедитесь, что фаервол не блокирует порт.

### Authentication Errors

```
HTTP 401 Unauthorized
```

- Токен был инвалидирован (сервер делает это при `StopGame`). Клиент справляется
  сам: проверяет токен через HTTP, делает re-join за новым и переподключает
  WebSocket.
- Убедитесь, что сервер принимает новых игроков — ответы `match is full` и
  `already registered` фатальны, и клиент корректно завершается.

### Strategy Errors

```
NullReferenceException в Decide()
```

- Убедитесь, что стратегия обрабатывает крайние случаи: пустые списки клеток, устранённые игроки, нулевая энергия.
- Проверьте, что возвращённые действия имеют допустимые координаты `Target` в пределах карты.

### WebSocket Disconnections

```
WebSocket closed unexpectedly
```

- Клиент переподключается сам: проверяет токен через HTTP, переиспользует его или
  делает re-join за новым, затем снова подключает WebSocket — с паузой 2 с между
  неудачными попытками и не более `MaxRetries` попыток без продвижения хода.
- Клиент сам шлёт ping каждые 20 с и ставит дедлайн на каждое чтение, поэтому
  полутяжёлое соединение (TCP жив, кадров нет) замечается, а не пережидается.
- После окончания матча клиент не выходит: он печатает финальный снимок и ждёт
  следующую игру.

### Build Errors

```
error NETSDK1004: File not found
```

- Убедитесь, что .NET 10 SDK установлен: `dotnet --version`
- Запустите `dotnet restore` для скачивания пакетов.

## Структура проекта

```
twclients/csharp/
├── TerritoryWars.Client.csproj
├── README.md
├── README.rus.md
├── config.json
├── Program.cs                    # Точка входа
├── Logger.cs                     # Двойной вывод: консоль + файл журнала
├── Config.cs                     # Разрешение настроек (CLI > config.json > defaults)
├── Wire.cs                       # Два общих JsonSerializerOptions: отправка и приём
├── ShutdownSignals.cs            # SIGTERM → та же отмена, что и Ctrl+C
├── Api/
│   ├── GameApiClient.cs          # HTTP-клиент: join / state / leaderboard
│   └── WebSocketConnection.cs    # read-pump событий WS + отправка действий
├── Game/
│   └── GameLoop.cs               # Основной игровой цикл
├── Models/
│   ├── Observation.cs            # Модель состояния игры
│   ├── Cell.cs                   # Модель клетки
│   ├── PublicPlayer.cs           # Модель информации об игроке
│   ├── Action.cs                 # Модель действия
│   ├── ActionMessage.cs          # Модель сообщения WebSocket
│   ├── JoinResponse.cs           # Модель ответа регистрации
│   ├── ServerEvent.cs            # Модель события сервера
│   └── Result.cs                 # Модель результата API
├── Strategy/
│   ├── IGameStrategy.cs          # Интерфейс стратегии
│   └── SimpleStrategy.cs         # Стратегия по умолчанию
├── build.sh / build.cmd          # Скрипты сборки
├── run.sh / run.cmd              # Скрипты запуска
└── Tests/
    ├── StrategyTests.cs          # Юнит-тесты (xUnit)
    ├── ConfigTests.cs            # Тесты ConfigLoader (xUnit)
    ├── JoinTests.cs              # Разбор join-ответов, фатальные ошибки (xUnit)
    ├── GameLoopTests.cs          # Игровой цикл на mock-API (xUnit)
    ├── WebSocketLivenessTests.cs # Живость канала событий, mock WS (xUnit)
    ├── WebSocketConnectionTests.cs # Дедлайн WS-handshake, endpoint из join (xUnit)
    ├── ActionSerializationTests.cs  # Wire-формат ACTION (xUnit)
    ├── ModelSerializationTests.cs   # Разбор ответов сервера моделями (xUnit)
    ├── CliArgumentTests.cs          # Неизвестная опция/без значения: usage + exit 1 (xUnit)
    ├── LoggerTests.cs               # Логгер, деградация недоступного logs_dir (xUnit)
    ├── ClientProcess.cs             # Хелпер запуска бинарника клиента процессом
    ├── SignalTests.cs            # Корректное завершение по SIGTERM (xUnit)
    ├── ProjectHygieneTests.cs    # В csproj нет неиспользуемых пакетов (xUnit)
    └── TerritoryWars.Client.Tests.csproj  # Тестовый проект
```
