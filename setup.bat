@echo off
rem Atomosidea first-time setup (Windows). Mac / Linux: setup.sh. Only Docker Desktop is required.
rem
rem   setup.bat              create .env (fill in what is missing), then build and start
rem   setup.bat --no-start   only create .env
rem   setup.bat --yes        ask nothing (pass Google values in GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET if needed)
rem
rem Safe to run again: values already in .env are never changed. The work is done in a container by setup\setup-env.sh.
setlocal
cd /d "%~dp0"
rem The container prints UTF-8 (Japanese)
chcp 65001 >nul

set "START=1"
set "SETUP_ARGS="
set "PAUSE_AT_END=1"

:PARSE
if "%~1"=="" goto PARSED
if /i "%~1"=="--no-start" (
    set "START=0"
    goto NEXT
)
if /i "%~1"=="--yes" goto YES
if /i "%~1"=="-y" goto YES
echo [ERROR] Unknown option: %~1   (use --no-start / --yes)
goto FAIL
:YES
set "SETUP_ARGS=--yes"
set "PAUSE_AT_END=0"
:NEXT
shift
goto PARSE
:PARSED

where docker >nul 2>&1
if errorlevel 1 (
    echo [ERROR] docker was not found. Install Docker Desktop first.
    goto FAIL
)
docker compose version >nul 2>&1
if errorlevel 1 (
    echo [ERROR] Docker Compose v2 ^(docker compose^) is not available. Update Docker Desktop.
    goto FAIL
)
docker info >nul 2>&1
if errorlevel 1 (
    echo [ERROR] Cannot reach Docker. Start Docker Desktop and try again.
    goto FAIL
)

docker compose -f setup\compose.yml run --rm --quiet-pull setup %SETUP_ARGS%
if errorlevel 1 (
    echo [ERROR] Could not prepare .env ^(see the messages above^).
    goto FAIL
)

if "%START%"=="0" (
    echo .env is ready. Start with: docker compose up -d --build
    goto DONE
)

echo.
echo Building and starting ^(the first build can take tens of minutes^)...
docker compose up -d --build
if errorlevel 1 (
    echo.
    echo [ERROR] Failed to start. Common causes:
    echo   - secret check failed: docker logs atmosidea-secret-check ^(shows variable names, not values^)
    echo   - port 3001 is used by something else
    echo   - networks in docker-compose.yml changed: run stop.bat, then setup.bat again
    goto FAIL
)

echo.
echo =================================================
echo  Running: http://localhost:3001
echo =================================================
echo Create the first admin with "Sign up" - "Register as admin".
echo The admin code is ADMIN_REGISTRATION_CODE in .env.

:DONE
if "%PAUSE_AT_END%"=="1" pause
exit /b 0

:FAIL
if "%PAUSE_AT_END%"=="1" pause
exit /b 1
