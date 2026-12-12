@echo off
cd /d "%~dp0"
echo === Starting Territory Wars server ===
bin\twserver.exe -config config.json
