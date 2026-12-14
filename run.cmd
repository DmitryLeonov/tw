@echo off
REM Launch server + 5 Go + 5 Python + 5 C# clients. The server fills the
REM remaining player slots with built-in bots (max_players - registered clients).
REM
REM Usage:
REM   run.cmd              ^| server + all 15 clients (+ bots fill the rest)
REM   run.cmd --no-go      ^| skip Go clients
REM   run.cmd --no-python  ^| skip Python clients
REM   run.cmd --no-csharp  ^| skip C# clients
REM   run.cmd --no-bots    ^| server without bots (clients play)
REM   run.cmd --force-start| start game after clients register
REM   run.cmd --no-browser | do not open the viewer in the default browser
REM
REM If Windows Terminal (wt) is installed, run.cmd reopens itself in a tab of
REM a brand-new wt window ("wt -w new"): that console tab (with the menu) is
REM created first (tab 0), the server and every client open in further tabs of
REM the same window, and the SERVER tab (tab 1) is the active one after
REM startup — the operator sees the game-over prompt there and can press Enter
REM without switching tabs (deliberate; the Enter-wait behavior
REM itself is intentional). Inside a terminal tab "wt -w 0" always
REM addresses the window hosting that tab, which is more reliable than window
REM names (microsoft/terminal#17799: name lookup can miss and open stray
REM windows instead of tabs). Each wt call ends with "focus-tab -t 1",
REM keeping the server tab active.
REM Without wt each process gets its own console window and run.cmd keeps
REM running where it was started.
REM Internal flag --in-wt marks the reopened tab and prevents relaunch loops.
REM The interactive menu at the end matches run.sh exactly
REM (1 start, 2 stop, 3 pause, 4 resume, 5 state, 6 leaderboard, q quit).

setlocal enabledelayedexpansion

REM SCRIPT_DIR carries NO trailing backslash: "dir\" would pass a literal quote
REM to wt (the \" escape in Windows argv parsing) and corrupt the command line.
REM The :~-2,1 test skips stripping only for the bare drive root (e.g. "C:\").
set "SCRIPT_DIR=%~dp0"
if "!SCRIPT_DIR:~-1!"=="\" if not "!SCRIPT_DIR:~-2,1!"==":" set "SCRIPT_DIR=!SCRIPT_DIR:~0,-1!"
set "SERVER_DIR=%SCRIPT_DIR%\twserver"
set "SERVER_BIN=%SERVER_DIR%\bin\twserver.exe"
set "CLIENTS_DIR=%SCRIPT_DIR%\twclients"

set NUM_GO=5
set NUM_PYTHON=5
set NUM_CSHARP=5
REM Bots: the server fills the remaining slots (max_players - registered clients)

set RUN_BOTS=true
set RUN_GO=true
set RUN_PYTHON=true
set RUN_CSHARP=true
set RUN_FORCE_START=false
set RUN_BROWSER=true

REM Parse flags (skip if no arguments). Unknown flags are refused with a
REM usage line: silently ignoring a typo like --no-bot would start the full
REM configuration the operator did not ask for (parity with run.sh,
REM twclients/AGENTS §17.1). FLAG_KNOWN is reset per loop
REM iteration; delayed expansion is enabled above.
if "%*" neq "" (
    for %%a in (%*) do (
        set "FLAG_KNOWN=false"
        REM No space before "&": the value would otherwise carry a trailing
        REM space and break the =="true" comparisons below.
        if "%%a"=="--no-go"        (set RUN_GO=false&set "FLAG_KNOWN=true")
        if "%%a"=="--no-python"    (set RUN_PYTHON=false&set "FLAG_KNOWN=true")
        if "%%a"=="--no-csharp"    (set RUN_CSHARP=false&set "FLAG_KNOWN=true")
        if "%%a"=="--no-bots"      (set RUN_BOTS=false&set "FLAG_KNOWN=true")
        if "%%a"=="--force-start"  (set RUN_FORCE_START=true&set "FLAG_KNOWN=true")
        if "%%a"=="--no-browser"   (set RUN_BROWSER=false&set "FLAG_KNOWN=true")
        REM Internal: --in-wt marks the instance reopened inside the wt console tab.
        if "%%a"=="--in-wt"        (set RUN_IN_WT=true&set "FLAG_KNOWN=true")
        if "!FLAG_KNOWN!"=="false" (
            echo Unknown option: %%a
            REM Closing parens are escaped: an unescaped ")" would end the
            REM enclosing if/for block here.
            echo Usage: run.cmd [--no-go^] [--no-python^] [--no-csharp^] [--no-bots^] [--force-start^] [--no-browser^]
            exit /b 1
        )
    )
)

REM Windows Terminal detection: when wt exists the script reopens itself in
REM its tab (see relaunch below); otherwise each process gets its own window.
REM wt is an app execution alias in %LOCALAPPDATA%\Microsoft\WindowsApps;
REM some systems drop that folder from PATH, so check it explicitly too.
set "USE_WT=false"
set "WT=wt"
where wt >nul 2>&1 && set "USE_WT=true"
if "!USE_WT!"=="false" if exist "%LOCALAPPDATA%\Microsoft\WindowsApps\wt.exe" (
    set "USE_WT=true"
    set "WT=%LOCALAPPDATA%\Microsoft\WindowsApps\wt.exe"
)
if "!USE_WT!"=="false" echo NOTE: Windows Terminal wt not found - processes will open in separate console windows.

REM Refuse to run if a server from a previous session is still listening:
REM its own console window is interactive, so the server ignores Ctrl+C and
REM SIGINT by design (twserver/AGENTS §5.5) - taskkill is the way out.
curl -s -m 2 http://localhost:8080/health >nul 2>&1 && (
    echo ERROR: a server is already listening on :8080 [likely from a previous run].
    echo Stop it first:  taskkill /f /im twserver.exe
    exit /b 1
)

REM Self-relaunch into Windows Terminal: reopen this script (full flow: build,
REM server, clients, menu console) in a tab of a brand-new wt window (-w new)
REM and let this outer instance exit. The reopened instance is inside that
REM window, so all its later "wt -w 0" calls address exactly this window.
if not defined RUN_IN_WT (
    if "!USE_WT!"=="true" (
        echo Reopening in a Windows Terminal window...
        REM %* must be carried over: dropping it silently lost every user
        REM flag (--no-bots, --force-start, ...) in the reopened instance
        "%WT%" -w new new-tab --title "TW Console" -d "%SCRIPT_DIR%" cmd /k call "%~f0" --in-wt %*
        exit /b 0
    )
)
if defined RUN_IN_WT echo === Running in a Windows Terminal window - other tabs open in background ===

REM Build server
echo === Building server ===
cd /d "%SERVER_DIR%"
go build -o bin\twserver.exe .\cmd\server
if errorlevel 1 (echo ERROR: server build failed & exit /b 1)

REM Build Go client
if "%RUN_GO%"=="true" (
    echo === Building Go client ===
    cd /d "%CLIENTS_DIR%\golang"
    go build -o bin\twclient.exe .\cmd\client
    if errorlevel 1 (echo ERROR: Go client build failed & exit /b 1)
)

REM Build C# client
if "%RUN_CSHARP%"=="true" (
    echo === Building C# client ===
    cd /d "%CLIENTS_DIR%\csharp"
    dotnet publish -c Release
    if errorlevel 1 (
        echo ERROR: C# build failed - C# clients will be skipped [stale DLL is NOT launched].
        set RUN_CSHARP=false
    )
)

REM Launch guard (parity with run.sh): never start a stale or
REM missing published DLL - without it the C# clients are skipped even if
REM the build step above somehow passed.
if "%RUN_CSHARP%"=="true" if not exist "%CLIENTS_DIR%\csharp\bin\Release\net10.0\publish\TerritoryWars.Client.dll" (
    echo WARNING: published C# DLL not found - C# clients will be skipped.
    set RUN_CSHARP=false
)

REM Start server
echo === Starting server ===
if "%RUN_BOTS%"=="true" (
    set "SERVER_CONFIG=%SERVER_DIR%\config.json"
    echo Server started [bots enabled]
) else (
    REM Config next to the server's own config.json: relative paths inside it
    REM (results_dir, default "results"; logs_dir) resolve against the config
    REM file's directory, so results land in %SERVER_DIR%\results for both
    REM paths. logs_dir is required: without it the server logs only to
    REM stdout, which is redirected away, and the startup-fail hint below
    REM would point at a log that never exists.
    set "SERVER_CONFIG=%SERVER_DIR%\server_nobots.json"
    echo { "port": 8080, "max_players": 30, "max_turns": 200, "width": 40, "height": 40, "turn_delay": "1s", "logs_dir": "logs", "bots_enabled": false } > "!SERVER_CONFIG!"
    echo Server started [no bots -- clients play]
)
if "!USE_WT!"=="true" (
    REM Server tab becomes the active tab: -w 0 is the window hosting this
    REM console tab, the server tab is created as tab 1, and focus-tab -t 1
    REM keeps it active.
    "%WT%" -w 0 new-tab --title "TW Server" --startingDirectory "%SERVER_DIR%" cmd /c bin\twserver.exe -config "!SERVER_CONFIG!" ; focus-tab -t 1
) else (
    start "TW Server" /D "%SERVER_DIR%" "%SERVER_BIN%" -config "!SERVER_CONFIG!"
)

REM Server liveness guard (parity with run.sh): the detached
REM start hides an immediate startup failure, so the operator would sit in
REM the menu waiting for a server that is already gone. cmd cannot own the
REM PID of a start/wt child, so the guard matches the image name - coarse on
REM purpose, it only answers "did the server survive its first second".
timeout /t 1 /nobreak >nul
tasklist /FI "IMAGENAME eq twserver.exe" 2>nul | find /i "twserver.exe" >nul || (
    echo ERROR: server exited immediately - see twserver\logs\server.log
    exit /b 1
)

REM Wait for server. 10 attempts x 1s is the same 10s budget as run.sh
REM (20 x sleep 0.5).
echo Waiting for server to be ready...
for /l %%i in (1,1,10) do (
    curl -s -m 2 http://localhost:8080/health >nul 2>&1 && goto :server_ready
    timeout /t 1 /nobreak >nul
)
echo WARNING: server did not answer /health within 10s - it may have failed to start or bind the port.
goto :start_clients

:server_ready
echo Server is ready
REM Open the viewer in the default browser once the server answers.
if "%RUN_BROWSER%"=="true" start "" http://localhost:8080

:start_clients
REM uv guard (parity with run.sh): without uv every Python
REM client window or tab dies instantly, so skip them with a message
REM instead of pretending they started. Runs before the wt branch because
REM both launch paths use uv.
if "%RUN_PYTHON%"=="true" (
    where uv >nul 2>&1 || (
        echo === Skipping Python clients [uv not found] ===
        set RUN_PYTHON=false
    )
)

REM In wt mode all client tabs are created in ONE wt call ending with
REM "focus-tab -t 1": client tabs appear in the background and the server
REM tab (tab 1, created above) stays active (decision).
if "!USE_WT!"=="true" goto :start_clients_wt

REM Start Go clients
if "%RUN_GO%"=="true" (
    echo === Starting %NUM_GO% Go clients ===
    for /l %%i in (1,1,%NUM_GO%) do (
        start "GoClient%%i" /I cmd.exe /c "cd /d "%CLIENTS_DIR%\golang" && "%CLIENTS_DIR%\golang\bin\twclient.exe" --name GoClient%%i --config "%CLIENTS_DIR%\golang\config.json""
        echo   GoClient%%i started
    )
)

REM Start Python clients
if "%RUN_PYTHON%"=="true" (
    echo === Starting %NUM_PYTHON% Python clients ===
    for /l %%i in (1,1,%NUM_PYTHON%) do (
        start "PythonClient%%i" /I cmd.exe /c "cd /d "%CLIENTS_DIR%\python" && uv run python main.py --name PythonClient%%i --config "%CLIENTS_DIR%\python\config.json""
        echo   PythonClient%%i started
    )
)

REM Start C# clients (delayed because dotnet takes time to load)
if "%RUN_CSHARP%"=="true" (
    echo === Starting %NUM_CSHARP% C# clients [delayed 15s] ===
    timeout /t 15 /nobreak >nul
    for /l %%i in (1,1,%NUM_CSHARP%) do (
        start "CSharpClient%%i" /I cmd.exe /c "cd /d "%CLIENTS_DIR%\csharp" && dotnet exec bin\Release\net10.0\publish\TerritoryWars.Client.dll --name CSharpClient%%i --config "%CLIENTS_DIR%\csharp\config.json" --strategy simple"
        echo   CSharpClient%%i started
    )
)
goto :clients_done

:start_clients_wt
set "WT_TABS="
REM The --config paths are absolute on purpose: the :cmd_quit cleanup matches
REM command lines anchored on SCRIPT_DIR (see there), and a tab command line
REM carrying only "config.json" would be invisible to that filter.
if "%RUN_GO%"=="true" (
    echo === Starting %NUM_GO% Go clients ===
    for /l %%i in (1,1,%NUM_GO%) do (
        set "WT_TABS=!WT_TABS! new-tab --title GoClient%%i -d "%CLIENTS_DIR%\golang" cmd /c bin\twclient.exe --name GoClient%%i --config "!CLIENTS_DIR!\golang\config.json" ;"
    )
    echo   %NUM_GO% Go client tabs queued
)
if "%RUN_PYTHON%"=="true" (
    echo === Starting %NUM_PYTHON% Python clients ===
    for /l %%i in (1,1,%NUM_PYTHON%) do (
        set "WT_TABS=!WT_TABS! new-tab --title PythonClient%%i -d "%CLIENTS_DIR%\python" cmd /c uv run python main.py --name PythonClient%%i --config "!CLIENTS_DIR!\python\config.json" ;"
    )
    echo   %NUM_PYTHON% Python client tabs queued
)
if "%RUN_CSHARP%"=="true" (
    echo === Starting %NUM_CSHARP% C# clients ===
    for /l %%i in (1,1,%NUM_CSHARP%) do (
        set "WT_TABS=!WT_TABS! new-tab --title CSharpClient%%i -d "%CLIENTS_DIR%\csharp" cmd /c dotnet exec bin\Release\net10.0\publish\TerritoryWars.Client.dll --name CSharpClient%%i --config "!CLIENTS_DIR!\csharp\config.json" --strategy simple ;"
    )
    echo   %NUM_CSHARP% C# client tabs queued
)
REM Every entry in WT_TABS ends with " ;", so focus-tab directly follows the
REM last new-tab. -w 0 keeps all tabs in this window; focus-tab -t is 0-based,
REM so -t 1 re-activates the server tab (tab 1, created right after this
REM console tab).
"%WT%" -w 0 !WT_TABS! focus-tab -t 1

:clients_done

REM If --force-start, wait for clients to register then start the game
if "%RUN_FORCE_START%"=="true" (
    echo === Waiting for clients to register [15s] ===
    timeout /t 15 /nobreak >nul
    echo === Starting game manually ===
    curl -s -m 5 -X POST http://localhost:8080/api/v1/start
    echo.
)

REM No implicit auto-start: the game starts only via --force-start or menu
REM item 1, exactly like run.sh.

echo.
echo === All processes started ===
echo Server:        started
REM Only report what actually started: --no-* flags, the uv guard and the
REM C# build failure all set RUN_* to false, and unconditional lines here
REM promised instances that never launched (parity with run.sh
REM which prints one line per non-empty PID list).
if "%RUN_GO%"=="true"     (echo Go clients:    %NUM_GO% instances)
if "%RUN_PYTHON%"=="true" (echo Python clients: %NUM_PYTHON% instances)
if "%RUN_CSHARP%"=="true" (echo C# clients:    %NUM_CSHARP% instances)
if "%RUN_BOTS%"=="true" (echo Bots:          server fills the remaining slots) else (echo Bots:          disabled --no-bots)
echo.
echo Viewer: http://localhost:8080/viewer
echo Logs:   twserver\logs\server.log, twclients\{golang,python,csharp}\logs\^<client_name^>.log

REM Interactive console - sends commands to the server via REST API.
REM Mirrors the run.sh console menu and the built-in server console commands.
set "SERVER_URL=http://localhost:8080"

:console_loop
echo.
echo === Server Console ===
echo   1^) start  - start the game
echo   2^) stop   - stop the game
echo   3^) pause  - pause the game
echo   4^) resume - resume the game
echo   5^) state  - show game state (viewer snapshot)
echo   6^) leaderboard - show leaderboard
echo   q^) quit   - stop all processes
echo.
set "CMD_OPT="
REM Reset errorlevel before the prompt: set /p sets 1 only at EOF and does
REM not clear a leftover value on success. Without this reset, a previous
REM iteration that failed (state/leaderboard against a dead server) left 1
REM behind, and a plain Enter then tripped the EOF guard below — the console
REM announced "stdin closed" and exited exactly when the server was down.
REM ver >nul is the idiomatic reset; the guard itself stays as is.
ver >nul
set /p CMD_OPT=Command [1-6/q]: 
REM EOF guard (parity with run.sh): with stdin closed (redirected input, CI,
REM pipe) set /p reads nothing, leaves CMD_OPT empty and reports an error, so
REM the unknown-command branch below would reprint the menu at full CPU
REM forever. Empty input plus a failed read means EOF; a plain Enter leaves
REM errorlevel alone and stays "Unknown command".
if errorlevel 1 if "!CMD_OPT!"=="" (
    echo.
    echo stdin closed - console exiting; server and clients keep running.
    echo Use 'q' interactively, or POST /api/v1/stop, to stop them.
    goto :console_exit
)
if "!CMD_OPT!"=="1" goto :cmd_start
if "!CMD_OPT!"=="2" goto :cmd_stop
if "!CMD_OPT!"=="3" goto :cmd_pause
if "!CMD_OPT!"=="4" goto :cmd_resume
if "!CMD_OPT!"=="5" goto :cmd_state
if "!CMD_OPT!"=="6" goto :cmd_leaderboard
if /i "!CMD_OPT!"=="q" goto :cmd_quit
if /i "!CMD_OPT!"=="quit" goto :cmd_quit
echo Unknown command: !CMD_OPT!
goto :console_loop

:cmd_start
echo Starting game...
call :api_post !SERVER_URL!/api/v1/start
goto :console_loop

:cmd_stop
echo Stopping game...
call :api_post !SERVER_URL!/api/v1/stop
goto :console_loop

:cmd_pause
echo Pausing game...
call :api_post !SERVER_URL!/api/v1/pause
goto :console_loop

:cmd_resume
echo Resuming game...
call :api_post !SERVER_URL!/api/v1/resume
goto :console_loop

:cmd_state
REM /api/v1/state needs a player Bearer token; the viewer snapshot is
REM the auth-free read-only view of the same board. Pretty-printed like
REM run.sh: json.tool when a Python launcher is available
REM raw JSON otherwise - the same fallback run.sh has for python3.
curl -s -m 10 !SERVER_URL!/api/v1/viewer/state | py -3 -m json.tool 2>nul || curl -s -m 10 !SERVER_URL!/api/v1/viewer/state
goto :console_loop

:cmd_leaderboard
curl -s -m 10 !SERVER_URL!/api/v1/leaderboard | py -3 -m json.tool 2>nul || curl -s -m 10 !SERVER_URL!/api/v1/leaderboard
goto :console_loop

REM Menu POST helper: report by HTTP status, not by curl's exit code — curl
REM exits 0 on 4xx/5xx as well, so the old "curl ... || echo FAIL" printed
REM the error body and stayed silent on success: a 409 "game already
REM started" looked like OK (run.sh parity: same OK/FAIL by status). The
REM body stays visible, it carries the server's reason.
:api_post
set "HTTP_CODE="
del "%TEMP%\tw_api_body.tmp" 2>nul
for /f "usebackq delims=" %%c in (`curl -s -m 10 -X POST -w "%%{http_code}" -o "%TEMP%\tw_api_body.tmp" %1`) do set "HTTP_CODE=%%c"
type "%TEMP%\tw_api_body.tmp" 2>nul
if defined HTTP_CODE if "%HTTP_CODE:~0,1%"=="2" (echo  OK& goto :eof)
if defined HTTP_CODE (echo  FAIL - HTTP %HTTP_CODE%) else (echo  FAIL - server did not answer)
goto :eof

:cmd_quit
echo Stopping all processes...
curl -s -m 5 -X POST http://localhost:8080/api/v1/stop >nul 2>&1
REM Kill the server and all clients we launched. Windows has no graceful
REM signal for the server (its console window is interactive) and in wt mode
REM we do not own their PIDs, so match command lines — but anchored on this
REM script's directory: an unanchored pattern also killed a second checkout
REM running its own match in another window. Every launched command line
REM carries an absolute path under SCRIPT_DIR (server config, client binary
REM or --config), which is what the anchor matches. Patterns contain regex
REM escapes so this PowerShell line cannot match itself. The Go alternative
REM allows up to three characters between twclient.exe and --name: in the
REM separate-windows mode the process command line carries the quoted
REM program path ("...\twclient.exe" --name GoClient1), so a strict single
REM space never matched and 'q' left every Go client connected to the dead
REM server; in wt mode the path is unquoted and one space is enough.
powershell -NoProfile -Command "$root=[regex]::Escape('!SCRIPT_DIR!'); Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.CommandLine -match $root -and $_.CommandLine -match 'twserver\.exe|twclient\.exe.{0,3}--name GoClient|main\.py --name PythonClient|TerritoryWars\.Client\.dll' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }"
echo All processes stopped.
REM In wt mode close this console tab too (plain 'exit', not 'exit /b'), so
REM the whole window goes away; its other tabs already died with processes.
if defined RUN_IN_WT (exit) else (exit /b 0)

:console_exit
REM Reached only on EOF: leave the console exactly like run.sh does — the
REM server and the clients keep running, stopping them stays a deliberate
REM 'q' or POST /api/v1/stop. In wt mode the console tab was started with
REM "cmd /k", so the tab remains at its prompt instead of closing.
exit /b 0
