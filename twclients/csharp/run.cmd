@echo off
rem Usage: run.cmd [--name NAME] [--config PATH] [--strategy STRATEGY]
rem
rem Same option set as run.sh (twclients/AGENTS §17.1); the
rem client itself accepts more flags - run it directly, see README.
cd /d "%~dp0"
echo === Starting Territory Wars C# client ===
set NAME=CSharpClient
set CONFIG=config.json
set STRATEGY=simple

:loop
if "%~1"=="" goto endloop
REM Known options consume their value pair; anything else is refused.
REM The old unconditional double shift swallowed an unknown token AND the
REM argument after it, so "run.cmd foo --name X" silently started with the
REM config name — while both READMEs promise a refusal.
REM An option without a value must be refused too: %~2 of a missing argument
REM is empty, and the old code started the client with an empty name (audit
REM #308). Values are quoted with ~ so a trailing space cannot ride along.
if "%~1"=="--name"     (if "%~2"=="" (echo Option --name requires a value& goto usage) else (set "NAME=%~2"&     shift& shift& goto loop))
if "%~1"=="--config"   (if "%~2"=="" (echo Option --config requires a value& goto usage) else (set "CONFIG=%~2"&   shift& shift& goto loop))
if "%~1"=="--strategy" (if "%~2"=="" (echo Option --strategy requires a value& goto usage) else (set "STRATEGY=%~2"& shift& shift& goto loop))

:usage
echo Unknown option: %~1
echo Usage: run.cmd [--name NAME] [--config PATH] [--strategy STRATEGY]
exit /b 1

:endloop
dotnet exec bin\Release\net10.0\publish\TerritoryWars.Client.dll --name "%NAME%" --config "%CONFIG%" --strategy "%STRATEGY%"
