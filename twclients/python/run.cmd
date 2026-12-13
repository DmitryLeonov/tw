@echo off
rem Usage: run.cmd [--name NAME] [--config PATH] [--log-level LEVEL]
rem
rem Same option set as run.sh (twclients/AGENTS §17.1, audit #193); the
rem client itself accepts more flags - run it directly, see README.
cd /d "%~dp0"
echo === Starting Territory Wars Python client ===
set NAME=PythonClient
set CONFIG=config.json
set LOGLEVEL=INFO

:loop
if "%~1"=="" goto endloop
REM Known options consume their value pair; anything else is refused.
if "%~1"=="--name"      (set NAME=%~2&     shift& shift& goto loop)
if "%~1"=="--config"    (set CONFIG=%~2&   shift& shift& goto loop)
if "%~1"=="--log-level" (set LOGLEVEL=%~2& shift& shift& goto loop)
echo Unknown option: %~1
echo Usage: run.cmd [--name NAME] [--config PATH] [--log-level LEVEL]
exit /b 1

:endloop
uv run python main.py --name %NAME% --config %CONFIG% --log-level %LOGLEVEL%
