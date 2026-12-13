"""Config resolution: CLI > config file > defaults (twclients/AGENTS §11.4).

Audit #187: the Go client returns DefaultConfig() when the file is absent
(internal/config.Load checks os.IsNotExist) and C# registers the JSON source
with optional: true. Python raised FileNotFoundError, so `--config
wron.json` ended the process with a traceback before the log file was even
opened — the same command line produced a running bot in two clients and a
crash in the third.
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


def test_build_config_reads_existing_file(tmp_path):
    path = tmp_path / "config.json"
    path.write_text('{"player_name": "FileBot", "http_timeout": 5}')
    config = client_main.build_config(_args(config=str(path)))
    assert config["player_name"] == "FileBot"
    assert config["http_timeout"] == 5
    # Keys the file does not mention keep their defaults.
    assert config["max_retries"] == 10
