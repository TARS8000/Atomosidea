@echo off
rem Restore Atomosidea from a backup (Windows). Mac / Linux: restore.sh. See Docs/AuroraLoginMove.md 3.4 and 3.5.
rem
rem   restore.bat --check FILE   only check the file (opens, not broken, keys match the manifest). Restores nothing
rem   restore.bat FILE           restore on a new machine: put .env, restore the DB and the Aurora-Link keys (does not start)
rem   restore.bat --start FILE   also run docker compose up -d at the end
rem   --pass FILE                passphrase file (or BACKUP_PASSPHRASE_FILE in the environment / .env)
rem   --force                    overwrite a machine that already has .env, accounts or other keys (old .env is kept)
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
set "R_FILE="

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
    echo Usage: restore.bat [--check] [--force] [--start] [--pass FILE] BACKUP_FILE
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
set "R_COMPOSE_FILE=%COMPOSE_FILE%"
set "R_PROJECT=%COMPOSE_PROJECT_NAME%"

rem Step 1: open and check (does not use the main compose file, no network)
set "COMPOSE_FILE="
set "COMPOSE_PROJECT_NAME="
set "COMPOSE_PROFILES="
if "%R_CHECK%"=="1" (
    docker compose -f backup\standalone.yml run --rm --quiet-pull -T check check
    if errorlevel 1 exit /b 1
    call :MAIN_COMPOSE
    if exist ".env" (
        docker compose ps --status running --services 2>nul | findstr /x "auth-db" >nul
        if not errorlevel 1 (
            docker compose run --rm --no-deps -T backup record-check >nul
            if errorlevel 1 (echo [WARNING] Could not record the check.) else (echo Recorded the check.)
        )
    )
    exit /b 0
)

if exist ".env" (
    if "%R_FORCE%"=="0" (
        echo [ERROR] This machine already has .env. Restoring overwrites it ^(use a checkout without .env, or --force^).
        exit /b 1
    )
    for /f %%t in ('powershell -NoProfile -Command "Get-Date -Format yyyyMMdd-HHmmss"') do set "R_TS=%%t"
    copy /y ".env" ".env.before-restore-!R_TS!" >nul
    echo Kept the current .env as .env.before-restore-!R_TS!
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
del "%R_LOG%" >nul 2>&1

call :MAIN_COMPOSE
echo Starting the databases: %R_DBS%
docker compose up -d --wait %R_DBS%
if errorlevel 1 (
    echo [ERROR] Could not start the databases.
    exit /b 1
)
docker compose run --rm --no-deps --quiet-pull -T backup restore
if errorlevel 1 (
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
echo Started. Check /admin/aurora: the node ID must match the backup and peers should connect within minutes.
exit /b 0

:MAIN_COMPOSE
set "COMPOSE_PROJECT_NAME=%R_PROJECT%"
if "%R_COMPOSE_FILE%"=="" (
    set "COMPOSE_FILE=docker-compose.yml;backup\compose.yml"
) else (
    set "COMPOSE_FILE=%R_COMPOSE_FILE%;backup\compose.yml"
)
exit /b 0
