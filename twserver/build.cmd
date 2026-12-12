@echo off
cd /d "%~dp0"
echo === Building Territory Wars server ===
go build -o bin\twserver.exe .\cmd\server
echo Done: bin\twserver.exe
