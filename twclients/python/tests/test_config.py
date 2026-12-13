"""Config resolution: CLI > config file > defaults (twclients/AGENTS §11.4).

Audit #187: the Go client returns DefaultConfig() when the file is absent
(internal/config.Load checks os.IsNotExist) and C# registers the JSON source
with optional: true. Python raised FileNotFoundError, so `--config
wron.json` ended the process with a traceback before the log file was even
opened — the same command line produced a running bot in two clients and a
crash in the third.

Audit #211 adds the other half of the same parity: the numeric keys are
validated (Go's `config.Load` replaces `<= 0`, C# uses `ParsePositiveInt`), so
a malformed number falls back to the default instead of reaching httpx.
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
    assert config["server"] == "http://localhost:8080"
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
    """§11.4 parity (audit #211): Go's config.Load replaces non-positive
    numbers with the default and C# reads them through ParsePositiveInt, so a
    malformed number means the same thing in all three clients. Python passed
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
    path.write_text('{"http_timeout": 2.5, "max_retries": 4}')
    config = client_main.build_config(_args(config=str(path)))

    assert config["http_timeout"] == 2.5
    assert config["max_retries"] == 4
    assert isinstance(config["max_retries"], int), (
        "max_retries is compared with the reconnect counter")


def test_build_config_reads_existing_file(tmp_path):
    path = tmp_path / "config.json"
    path.write_text('{"player_name": "FileBot", "http_timeout": 5}')
    config = client_main.build_config(_args(config=str(path)))
    assert config["player_name"] == "FileBot"
    assert config["http_timeout"] == 5
    # Keys the file does not mention keep their defaults.
    assert config["max_retries"] == 10
