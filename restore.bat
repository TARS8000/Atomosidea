@echo off
rem Restore Atomosidea from a backup (Windows). Mac / Linux: restore.sh. See Docs/AuroraLoginMove.md 3.4 and 3.5.
rem
rem   restore.bat --check FILE   only check the file (opens, not broken, keys match the manifest). Restores nothing
rem   restore.bat FILE           restore on a new machine: put .env, restore the DB and the Aurora-Link keys (does not start)
rem   restore.bat --start FILE   also run docker compose up -d at the end
rem   --pass FILE                passphrase file (or BACKUP_PASSPHRASE_FILE in the environment / .env)
rem   --force                    overwrite a machine that already has .env, accounts or other keys (old .env is kept)
rem   --confirm-node XXXXXXXX    with --force, to overwrite another site's keys: the first 8 characters of the
rem                              node ID that will be overwritten (shown when it stops)
rem
rem Never run two sites with the same keys. Stop the old machine first. Do not run setup.bat (it would make new keys).
rem Check out the same commit as the backup (shown as "commit" below).
setlocal EnableDelayedExpansion
cd /d "%~dp0"
chcp 65001 >nul

set "R_CHECK=0"
set "R_FORCE=0"
set "R_START=0"
set "R_PASS=%BACKUP_PASSPHRASE_FILE%"
set "R_CONFIRM="
set "R_FILE="
set "R_KEEP="

:PARSE
if "%~1"=="" goto PARSED
if /i "%~1"=="--check" (
    set "R_CHECK=1"
    shift
    goto PARSE
)
if /i "%~1"=="--force" (
    set "R_FORCE=1"
    shift
    goto PARSE
)
if /i "%~1"=="--start" (
    set "R_START=1"
    shift
    goto PARSE
)
if /i "%~1"=="--confirm-node" (
    set "R_CONFIRM=%~2"
    shift
    shift
    goto PARSE
)
if /i "%~1"=="--pass" (
    set "R_PASS=%~2"
    shift
    shift
    goto PARSE
)
set "R_FILE=%~1"
shift
goto PARSE
:PARSED

if "%R_FILE%"=="" (
    echo Usage: restore.bat [--check] [--force] [--confirm-node XXXXXXXX] [--start] [--pass FILE] BACKUP_FILE
    exit /b 2
)
if "%R_PASS%"=="" if exist ".env" (
    for /f "usebackq tokens=1,* delims==" %%a in (".env") do (
        if "%%a"=="BACKUP_PASSPHRASE_FILE" set "R_PASS=%%~b"
    )
)
if "%R_PASS%"=="" (
    echo [ERROR] No passphrase file. Use --pass.
    exit /b 1
)
if not exist "%R_FILE%" (
    echo [ERROR] %R_FILE% was not found.
    exit /b 1
)
if not exist "%R_PASS%" (
    echo [ERROR] The passphrase file %R_PASS% was not found.
    exit /b 1
)
for %%i in ("%R_FILE%") do (
    set "BACKUP_OUT_DIR=%%~dpi"
    set "BACKUP_FILE_NAME=%%~nxi"
)
if "%BACKUP_OUT_DIR:~-1%"=="\" set "BACKUP_OUT_DIR=%BACKUP_OUT_DIR:~0,-1%"
for %%i in ("%R_PASS%") do set "BACKUP_PASSPHRASE_FILE=%%~fi"
set "BACKUP_OUT_MODE=ro"
set "BACKUP_REPO_DIR=%CD%"
set "BACKUP_FORCE=%R_FORCE%"
set "BACKUP_CONFIRM_NODE=%R_CONFIRM%"
set "R_COMPOSE_FILE=%COMPOSE_FILE%"
set "R_PROJECT=%COMPOSE_PROJECT_NAME%"

rem Step 1: open and check (does not use the main compose file, no network)
set "COMPOSE_FILE="
set "COMPOSE_PROJECT_NAME="
set "COMPOSE_PROFILES="
if "%R_CHECK%"=="1" (
    docker compose -f backup\standalone.yml run --rm --quiet-pull -T check check
    if errorlevel 1 exit /b 1
    if not exist ".env" exit /b 0
    call :MAIN_COMPOSE
    docker compose ps --status running --services 2>nul | findstr /x "auth-db" >nul
    if errorlevel 1 exit /b 0
    call backup\lib.bat DB_IPS
    rem Recorded only when the backup has this site's current keys (node ID and login key)
    docker compose run --rm --no-deps -T backup record-check >nul
    set "R_RC=!errorlevel!"
    if "!R_RC!"=="0" (
        echo Recorded the check.
    ) else if "!R_RC!"=="4" (
        echo Not recorded: this backup does not have this site's current keys.
    ) else (
        echo [WARNING] Could not record the check.
    )
    exit /b 0
)

if exist ".env" (
    if "%R_FORCE%"=="0" (
        echo [ERROR] This machine already has .env. Restoring overwrites it ^(use a checkout without .env, or --force^).
        exit /b 1
    )
    for /f %%t in ('powershell -NoProfile -Command "Get-Date -Format yyyyMMdd-HHmmss"') do set "R_TS=%%t"
    set "R_KEEP=.env.before-restore-!R_TS!"
    copy /y ".env" "!R_KEEP!" >nul
    echo Kept the current .env as !R_KEEP!
)

set "R_LOG=%TEMP%\atomosidea-restore-%RANDOM%.txt"
docker compose -f backup\standalone.yml run --rm --quiet-pull -T check extract-env > "%R_LOG%" 2>&1
set "R_RC=%errorlevel%"
type "%R_LOG%"
if not "%R_RC%"=="0" (
    del "%R_LOG%" >nul 2>&1
    exit /b 1
)
set "R_DBS=auth-db"
findstr /c:" scope=all " "%R_LOG%" >nul 2>&1
if not errorlevel 1 set "R_DBS=auth-db app-db profile-db team-db"
rem The ASCII line: "backup:   scope=.. commit=.. node_id=.. login_kid=.."
set "R_COMMIT="
set "R_NODE="
for /f "tokens=3,4 delims= " %%c in ('findstr /c:" scope=" "%R_LOG%"') do (
    set "R_T=%%c"
    if "!R_T:~0,7!"=="commit=" set "R_COMMIT=!R_T:~7!"
    set "R_T=%%d"
    if "!R_T:~0,8!"=="node_id=" set "R_NODE=!R_T:~8!"
)
del "%R_LOG%" >nul 2>&1
set "R_HERE=unknown"
for /f %%i in ('git rev-parse HEAD 2^>nul') do set "R_HERE=%%i"
if not "!R_COMMIT!"=="" if /i not "!R_COMMIT!"=="unknown" if /i not "!R_COMMIT!"=="!R_HERE!" (
    echo [WARNING] This checkout ^(!R_HERE!^) is not the commit of the backup ^(!R_COMMIT!^).
    echo           With another version the DB may not match. Safer: git checkout !R_COMMIT! and restore again.
)

call :MAIN_COMPOSE
rem Stop if the restored .env's project name is used by another site on this machine (we would replace its DB)
call backup\lib.bat PROJECT
if defined L_ELSEWHERE (
    call :PUT_BACK
    echo [ERROR] The compose project "!L_PROJECT!" is used in another folder ^(!L_ELSEWHERE!^). Restoring would overwrite that site's DB.
    echo         Change COMPOSE_PROJECT_NAME in .env, or set COMPOSE_PROJECT_NAME to another name and run again.
    exit /b 1
)
if "%R_FORCE%"=="0" if not defined L_CONTAINERS if defined L_VOLUMES (
    call :PUT_BACK
    echo [ERROR] Volumes of the compose project "!L_PROJECT!" already exist ^(maybe another site's^). Check them; to overwrite, use --force.
    exit /b 1
)
echo This site: project !L_PROJECT!, files !COMPOSE_FILE!
echo Starting the databases: %R_DBS%
docker compose up -d --wait %R_DBS%
if errorlevel 1 (
    echo [ERROR] Could not start the databases.
    exit /b 1
)
rem Restore the DB and the keys; connect only to this site's DB containers
call backup\lib.bat DB_IPS
docker compose run --rm --no-deps --quiet-pull -T backup restore
set "R_RC=%errorlevel%"
if "%R_RC%"=="3" (
    call :PUT_BACK
    echo [ERROR] Stopped before changing anything ^(see the messages above^). The DB and the keys were not changed.
    exit /b 1
)
if not "%R_RC%"=="0" (
    echo [ERROR] Could not restore ^(see the messages above^).
    exit /b 1
)
docker compose run --rm -T db-role-init >nul
if errorlevel 1 (
    echo [ERROR] Could not set the DB role passwords.
    exit /b 1
)
echo Set the DB role passwords from .env.

if "%R_START%"=="0" (
    echo.
    echo Restored ^(not started yet^). Next:
    echo   1. Make sure the old machine is stopped ^(never run two sites with the same keys^)
    echo   2. If this site's public address changed, fix AURORA_PUBLIC_ENDPOINTS in .env
    echo   3. docker compose up -d --build
    echo   4. In /admin/aurora, check the node ID and the login key fingerprint match the ones above
    exit /b 0
)
docker compose up -d --build
if errorlevel 1 (
    echo [ERROR] Failed to start.
    exit /b 1
)
docker compose ps --status running --services 2>nul | findstr /x "aurora-edge" >nul
if errorlevel 1 goto STARTED
if "!R_NODE!"=="" goto STARTED
rem A just-started edge may not answer yet: look every 3 seconds, up to 10 times.
rem (ping, not timeout: timeout fails at once when there is no console, e.g. in Task Scheduler)
set "R_RUNNING="
set "R_TRY=0"
:WAIT_EDGE
set /a R_TRY+=1
ping -n 4 127.0.0.1 >nul
for /f "tokens=2 delims=:, " %%n in ('docker compose exec -T aurora-edge /aurora-edge status --json 2^>nul ^| findstr /c:"\"node_id\":"') do (
    if not defined R_RUNNING set "R_RUNNING=%%~n"
)
if not defined R_RUNNING if !R_TRY! lss 10 goto WAIT_EDGE
if not "!R_RUNNING!"=="!R_NODE!" (
    echo [ERROR] The running Aurora-Link node ID ^(!R_RUNNING!^) is not the one in the backup ^(!R_NODE!^).
    exit /b 1
)
echo The running Aurora-Link node ID is the same as the backup.
:STARTED
echo Started. Check /admin/aurora: the node ID must match the backup and peers should connect within minutes.
exit /b 0

:MAIN_COMPOSE
rem This site's compose files (the running auth-db's label, else COMPOSE_FILE / .env / override) + backup\compose.yml
set "COMPOSE_PROJECT_NAME=%R_PROJECT%"
set "COMPOSE_FILE=%R_COMPOSE_FILE%"
call backup\lib.bat COMPOSE
exit /b 0

:PUT_BACK
rem Stopped before changing anything: put the previous .env back (or remove the one we placed)
if defined R_KEEP (
    move /y "!R_KEEP!" ".env" >nul
    echo Put the previous .env back.
) else (
    del ".env" >nul 2>&1
    echo Removed the .env that was placed.
)
exit /b 0
