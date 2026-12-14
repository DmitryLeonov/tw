"""Config resolution: CLI > config file > defaults (twclients/AGENTS §11.4).

The Go client returns DefaultConfig() when the file is absent
(internal/config.Load checks os.IsNotExist) and C# registers the JSON source
with optional: true. Python raised FileNotFoundError, so `--config
wron.json` ended the process with a traceback before the log file was even
opened — the same command line produced a running bot in two clients and a
crash in the third.

 Adds the other half of the same parity: the numeric keys are
validated (Go's `config.Load` replaces `<= 0`, C# uses `ParsePositiveInt`), so
a malformed number falls back to the default instead of reaching httpx.

 Close the remaining CLI/config gaps against the Go client:
log_level values are resolved by setup_logging (§11), not rejected by
argparse; config.json is read without a flag; and a broken config file warns
and falls back instead of ending the process with a traceback.
"""

import argparse
import logging

import main as client_main


def _args(**overrides):
    base = dict(config="config.json", server=None, name=None, log_level=None)
    base.update(overrides)
    return argparse.Namespace(**base)


def test_load_config_missing_file_returns_empty(tmp_path):
    """No exception: the caller merges {} over the defaults."""
    assert client_main.load_config(str(tmp_path / "absent.json")) == {}


def test_load_config_missing_file_is_reported(tmp_path, caplog):
    """Silent fallback hides a mistyped path — the client must say so."""
    path = tmp_path / "wron.json"
    with caplog.at_level(logging.WARNING, logger="territory_wars"):
        client_main.load_config(str(path))
    assert "not found" in caplog.text
    assert "wron.json" in caplog.text


def test_build_config_falls_back_to_defaults(tmp_path):
    """The documented defaults apply when the config file does not exist."""
    config = client_main.build_config(
        _args(config=str(tmp_path / "absent.json")))
    assert config["server"] == "http://127.0.0.1:8080"
    assert config["player_name"] == "StudentBot"
    assert config["http_timeout"] == 10
    assert config["max_retries"] == 10
    assert config["strategy"] == "simple"


def test_build_config_cli_beats_missing_file(tmp_path):
    """§11.4 order is unchanged by the fallback: flags still win."""
    config = client_main.build_config(
        _args(config=str(tmp_path / "absent.json"), server="http://host:1",
              name="Bot7"))
    assert config["server"] == "http://host:1"
    assert config["player_name"] == "Bot7"


def test_build_config_rejects_non_numeric_timeouts(tmp_path, caplog):
    """§11.4 parity: Go's config.Load decodes the file key by key and
    keeps the default for a value of the wrong type, C# reads numbers through
    ParsePositiveInt, so a malformed number means the same thing in all three
    clients — Go used to reject the whole file here and exit 1. Python passed
    the raw JSON value to httpx/websockets and the reconnect comparison, and
    the run died with a TypeError deep inside a request."""
    path = tmp_path / "config.json"
    path.write_text('{"http_timeout": "ten", "max_retries": "many"}')
    with caplog.at_level(logging.WARNING, logger="territory_wars"):
        config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 10
    assert config["max_retries"] == 10
    assert isinstance(config["max_retries"], int)
    assert "http_timeout" in caplog.text
    assert "max_retries" in caplog.text


def test_build_config_rejects_non_positive_numbers(tmp_path):
    """0 and negatives are refused the same way, otherwise max_retries=0
    would end the run before the first reconnect attempt."""
    path = tmp_path / "config.json"
    path.write_text('{"http_timeout": 0, "max_retries": -3}')
    config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 10
    assert config["max_retries"] == 10


def test_build_config_keeps_valid_numbers(tmp_path):
    path = tmp_path / "config.json"
    path.write_text('{"http_timeout": 5, "max_retries": 4}')
    config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 5
    assert config["max_retries"] == 4
    assert isinstance(config["http_timeout"], int), (
        "Go decodes the key into int, C# through int.TryParse")
    assert isinstance(config["max_retries"], int), (
        "max_retries is compared with the reconnect counter")


def test_build_config_rejects_fractional_numbers(tmp_path):
    """Numeric keys are integers in every binding, so a float form is not
    usable: Go decodes the key into int and rejects 2.5 and 10.0 alike,
    C#'s int.TryParse rejects both strings. Truncating or accepting them
    here would give Python a different timeout than the other clients read
    from the same file (§11.4)."""
    path = tmp_path / "config.json"
    path.write_text('{"http_timeout": 2.5, "max_retries": 10.0}')
    config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 10
    assert config["max_retries"] == 10


def test_build_config_accepts_integer_valued_strings(tmp_path):
    """"10" stays usable: C# reads every JSON number through its
    string-typed configuration stack, and Python matched that before; only
    the float form is refused."""
    path = tmp_path / "config.json"
    path.write_text('{"http_timeout": "5", "max_retries": "4"}')
    config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 5
    assert config["max_retries"] == 4
    assert isinstance(config["http_timeout"], int)
    assert isinstance(config["max_retries"], int)


def test_build_config_reads_existing_file(tmp_path):
    path = tmp_path / "config.json"
    path.write_text('{"player_name": "FileBot", "http_timeout": 5}')
    config = client_main.build_config(_args(config=str(path)))
    assert config["player_name"] == "FileBot"
    assert config["http_timeout"] == 5
    # Keys the file does not mention keep their defaults.
    assert config["max_retries"] == 10


def test_build_config_empty_string_falls_back_to_default(tmp_path):
    """Go's config.Load applies defaults for empty string fields and C#
    matches; an empty "strategy": "" used to exit 1 (build_strategy has no
    such name) and an empty "player_name": "" registered an empty name
    (409), while Go just played simple."""
    path = tmp_path / "config.json"
    path.write_text('{"player_name": "", "strategy": "", "server": ""}')
    config = client_main.build_config(_args(config=str(path)))
    assert config["player_name"] == "StudentBot"
    assert config["strategy"] == "simple"
    assert config["server"] == "http://127.0.0.1:8080"


def test_build_config_empty_string_cli_override_still_wins(tmp_path):
    """The empty-value fallback sits before the CLI merge (§11.4 order is
    unchanged): an explicit flag is never replaced by the default."""
    path = tmp_path / "config.json"
    path.write_text('{"strategy": ""}')
    config = client_main.build_config(_args(config=str(path), name="FlagBot"))
    assert config["player_name"] == "FlagBot"
    assert config["strategy"] == "simple"


# ---: набор log_level разбирает setup_logging, не argparse ---

def _setup_logging_at_root(level: str) -> int:
    """Вызывает setup_logging на чистом root-логгере и возвращает уровень.

    basicConfig — no-op, пока у root есть обработчики, а pytest держит там
    capture-хендлер, поэтому установленный уровень видно только на root,
    очищенном на время вызова; обработчики и уровень восстанавливаются.
    """
    root = logging.getLogger()
    saved_handlers, saved_level = root.handlers[:], root.level
    try:
        root.handlers.clear()
        client_main.setup_logging(level)
        return root.level
    finally:
        root.handlers[:] = saved_handlers
        root.setLevel(saved_level)


def test_parse_args_accepts_lowercase_log_level():
    """`choices=` отклонял «debug» кодом выхода 2 ещё до
    setup_logging, тогда как Go принимает любой регистр, а §11 для
    недопустимого значения закрепляет откат на INFO с предупреждением."""
    args = client_main.parse_args(["--log-level", "debug"])
    assert args.log_level == "debug"


def test_setup_logging_accepts_lowercase_debug():
    """§11: значение нормализует setup_logging, поэтому «debug» — это DEBUG."""
    assert _setup_logging_at_root("debug") == logging.DEBUG


def test_setup_logging_unknown_level_falls_back_to_info(caplog):
    """§11: неизвестное значение — это INFO и
    предупреждение в логе, а не отказ запуска."""
    main_logger = logging.getLogger("main")
    caplog.handler.setLevel(logging.WARNING)
    main_logger.addHandler(caplog.handler)
    try:
        level = _setup_logging_at_root("verbose")
    finally:
        main_logger.removeHandler(caplog.handler)
    assert level == logging.INFO
    assert "unknown log_level" in caplog.text


# ---: config.json по умолчанию читается без флага ---

def test_parse_args_defaults_config_to_config_json():
    """Go и C# без флага читают ./config.json; у Python args.config был
    пуст, и тот же каталог с config.json давал значения по умолчанию."""
    assert client_main.parse_args([]).config == "config.json"


def test_build_config_reads_cwd_config_without_flags(tmp_path, monkeypatch):
    """Значения файла побеждают дефолты при запуске без флагов (§11.4;
    относительный путь — от текущего каталога)."""
    (tmp_path / "config.json").write_text(
        '{"player_name": "CwdBot", "max_retries": 3}')
    monkeypatch.chdir(tmp_path)
    config = client_main.build_config(client_main.parse_args([]))
    assert config["player_name"] == "CwdBot"
    assert config["max_retries"] == 3
    # Ключи, которых в файле нет, остаются на значениях по умолчанию.
    assert config["server"] == "http://127.0.0.1:8080"


# ---: битый config.json не роняет процесс ---

def test_load_config_broken_json_returns_empty(tmp_path, caplog):
    """Обрезанный JSON давал трейсбек JSONDecodeError; Go печатает ошибку
    разбора и продолжает на значениях по умолчанию — тот же фолбэк."""
    path = tmp_path / "config.json"
    path.write_text('{"player_name": ')
    with caplog.at_level(logging.WARNING, logger="territory_wars"):
        assert client_main.load_config(str(path)) == {}
    assert "not valid JSON" in caplog.text
    assert "config.json" in caplog.text


def test_load_config_non_object_json_returns_empty(tmp_path, caplog):
    """`[1, 2, 3]` — валидный JSON, но не конфигурация: он доходил до
    config.update() и убивал процесс TypeError'ом."""
    path = tmp_path / "config.json"
    path.write_text("[1, 2, 3]")
    with caplog.at_level(logging.WARNING, logger="territory_wars"):
        assert client_main.load_config(str(path)) == {}
    assert "JSON object" in caplog.text
