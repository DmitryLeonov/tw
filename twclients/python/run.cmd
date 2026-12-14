@echo off
rem Usage: run.cmd [--name NAME] [--config PATH] [--log-level LEVEL]
rem
rem Same option set as run.sh (twclients/AGENTS §17.1); the
rem client itself accepts more flags - run it directly, see README.
cd /d "%~dp0"
echo === Starting Territory Wars Python client ===
set NAME=PythonClient
set CONFIG=config.json
set "LOGLEVEL="

:loop
if "%~1"=="" goto endloop
REM Known options consume their value pair; anything else is refused.
REM An option without a value must be refused too: %~2 of a missing argument
REM is empty, and the old code started the client with an empty name. Values
REM are quoted with ~ so a trailing space cannot ride along.
REM The requires-a-value path is a separate label: it must not print a false
REM "Unknown option" and must answer on stderr like run.sh does.
if "%~1"=="--name"      (if "%~2"=="" (echo Option --name requires a value 1>&2& goto needvalue) else (set "NAME=%~2"&     shift& shift& goto loop))
if "%~1"=="--config"    (if "%~2"=="" (echo Option --config requires a value 1>&2& goto needvalue) else (set "CONFIG=%~2"&   shift& shift& goto loop))
if "%~1"=="--log-level" (if "%~2"=="" (echo Option --log-level requires a value 1>&2& goto needvalue) else (set "LOGLEVEL=%~2"& shift& shift& goto loop))

:usage
echo Unknown option: %~1 1>&2
echo Usage: run.cmd [--name NAME] [--config PATH] [--log-level LEVEL] 1>&2
exit /b 1

:needvalue
echo Usage: run.cmd [--name NAME] [--config PATH] [--log-level LEVEL] 1>&2
exit /b 1

:endloop
rem The native flag reaches the client only when the operator passed it: a
rem seeded default would be a CLI flag overriding config.json (§11.4).
set "EXTRA="
if not "%LOGLEVEL%"=="" set EXTRA=--log-level %LOGLEVEL%
uv run python main.py --name "%NAME%" --config "%CONFIG%" %EXTRA%
