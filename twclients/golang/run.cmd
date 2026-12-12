@echo off
cd /d "%~dp0"
echo === Starting Territory Wars Go client ===
bin\twclient.exe --name GoClient --config config.json
