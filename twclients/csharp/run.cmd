@echo off
rem Usage: run.cmd [--name NAME] [--config PATH] [--strategy STRATEGY]
rem
rem Same option set as run.sh (twclients/AGENTS §17.1, audit #193); the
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
REM config name — while both READMEs promise a refusal (audit #258, #193).
if "%~1"=="--name"     (set NAME=%~2&     shift& shift& goto loop)
if "%~1"=="--config"   (set CONFIG=%~2&   shift& shift& goto loop)
if "%~1"=="--strategy" (set STRATEGY=%~2& shift& shift& goto loop)
echo Unknown option: %~1
echo Usage: run.cmd [--name NAME] [--config PATH] [--strategy STRATEGY]
exit /b 1

:endloop
dotnet exec bin\Release\net10.0\publish\TerritoryWars.Client.dll --name %NAME% --config %CONFIG% --strategy %STRATEGY%
