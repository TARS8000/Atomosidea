@echo off
rem Atomosidea backup (Windows). Mac / Linux: backup.sh. Only Docker Desktop is required. See Docs/AuroraLoginMove.md 3.
rem
rem   backup.bat            back up the keys (Aurora-Link identity.json / state.json), .env and auth_db
rem   backup.bat --all      also the works (app_db, profile_db, team_db, backend\storage_data)
rem   backup.bat --dir D:\atomosidea-backup --pass C:\Users\me\backup-pass.txt --keep 7,4,3
rem
rem The folder, passphrase file and how many to keep come from the options, environment variables or
rem BACKUP_DIR / BACKUP_PASSPHRASE_FILE / BACKUP_KEEP in .env. Put the folder on another disk or another machine.
rem Keep the passphrase file apart from .env, readable only by you. Run it once a day (Task Scheduler; see README).
setlocal EnableDelayedExpansion
cd /d "%~dp0"
chcp 65001 >nul

set "B_SCOPE=keys"
set "B_DIR=%BACKUP_DIR%"
set "B_PASS=%BACKUP_PASSPHRASE_FILE%"
set "B_KEEP=%BACKUP_KEEP%"

:PARSE
if "%~1"=="" goto PARSED
if /i "%~1"=="--all" (
    set "B_SCOPE=all"
    shift
    goto PARSE
)
if /i "%~1"=="--dir" (
    set "B_DIR=%~2"
    shift
    shift
    goto PARSE
)
if /i "%~1"=="--pass" (
    set "B_PASS=%~2"
    shift
    shift
    goto PARSE
)
if /i "%~1"=="--keep" (
    set "B_KEEP=%~2"
    shift
    shift
    goto PARSE
)
echo [ERROR] Unknown option: %~1   (use --all / --dir / --pass / --keep)
exit /b 2
:PARSED

if not exist ".env" (
    echo [ERROR] .env was not found. Run this in the top folder of this site.
    exit /b 1
)
rem Read only the non-secret settings from .env
for /f "usebackq tokens=1,* delims==" %%a in (".env") do (
    if "%%a"=="BACKUP_DIR" if "!B_DIR!"=="" set "B_DIR=%%~b"
    if "%%a"=="BACKUP_PASSPHRASE_FILE" if "!B_PASS!"=="" set "B_PASS=%%~b"
    if "%%a"=="BACKUP_KEEP" if "!B_KEEP!"=="" set "B_KEEP=%%~b"
)
if "%B_KEEP%"=="" set "B_KEEP=7,4,3"
if "%B_DIR%"=="" (
    echo [ERROR] No backup folder. Use --dir or BACKUP_DIR in .env.
    exit /b 1
)
if "%B_PASS%"=="" (
    echo [ERROR] No passphrase file. Use --pass or BACKUP_PASSPHRASE_FILE in .env.
    exit /b 1
)
if not exist "%B_DIR%\" (
    echo [ERROR] The backup folder %B_DIR% does not exist ^(is the external disk connected?^).
    exit /b 1
)
if not exist "%B_PASS%" (
    echo [ERROR] The passphrase file %B_PASS% does not exist.
    exit /b 1
)
for %%i in ("%B_DIR%") do set "B_DIR=%%~fi"
for %%i in ("%B_PASS%") do set "B_PASS=%%~fi"
for %%i in ("%B_DIR%") do set "B_DIR_DRIVE=%%~di"
for %%i in ("%B_PASS%") do set "B_PASS_DIR=%%~dpi"
if /i "%B_PASS_DIR%"=="%B_DIR%\" (
    echo [ERROR] Do not keep the passphrase file in the backup folder.
    exit /b 1
)
if /i "%B_DIR_DRIVE%"=="%~d0" (
    echo [WARNING] The backup folder is on the same disk as this site ^(%~d0^). If the machine breaks, both are lost.
    echo           Copy the backups to another disk or another machine.
)

set "BACKUP_COMMIT=unknown"
for /f %%i in ('git rev-parse HEAD 2^>nul') do set "BACKUP_COMMIT=%%i"
rem This site's compose files (COMPOSE_FILE in the environment or .env, docker-compose.override.yml) + backup\compose.yml
call backup\lib.bat COMPOSE
set "BACKUP_REPO_DIR=%CD%"
set "BACKUP_SCOPE=%B_SCOPE%"
set "BACKUP_KEEP=%B_KEEP%"
set "BACKUP_OUT_DIR=%B_DIR%"
set "BACKUP_OUT_MODE=rw"
set "BACKUP_PASSPHRASE_FILE=%B_PASS%"

docker compose ps --status running --services 2>nul | findstr /x "auth-db" >nul
if errorlevel 1 (
    echo [ERROR] auth-db is not running. Start the site first: docker compose up -d
    exit /b 1
)
rem Stop if this compose project belongs to a site in another folder (we would back up its DB with this .env)
call backup\lib.bat PROJECT
if defined L_ELSEWHERE (
    echo [ERROR] The compose project "!L_PROJECT!" belongs to another folder ^(!L_ELSEWHERE!^). Stopped.
    exit /b 1
)
rem IPs of this site's DB containers: backup/tool.sh connects only to these
call backup\lib.bat DB_IPS
echo This site: project !L_PROJECT!, files !COMPOSE_FILE!
docker compose run --rm --no-deps --quiet-pull -T backup backup
exit /b %errorlevel%
