@echo off
rem Helpers for backup.bat and restore.bat (Windows). Mac / Linux: backup/lib.sh.
rem   call backup\lib.bat COMPOSE   COMPOSE_FILE = this site's compose files (+ backup\compose.yml)
rem   call backup\lib.bat DB_IPS    BACKUP_DB_IPS = IPs of this site's DB containers (backup/tool.sh connects only to these)
rem   call backup\lib.bat PROJECT   L_PROJECT = compose project name, L_ELSEWHERE = a folder where another site uses it
rem The caller must use "setlocal EnableDelayedExpansion" and run in the top folder of the site.
goto %~1

:COMPOSE
rem Same order as docker compose: COMPOSE_FILE in the environment, then in .env, then docker-compose.yml
rem (+ docker-compose.override.yml). If the override is dropped, a site with renamed networks joins the default
rem backend-db-network and can reach another site's DB on the same machine.
set "L_SEP=%COMPOSE_PATH_SEPARATOR%"
set "L_FILES=%COMPOSE_FILE%"
set "L_ENV_SEP="
set "L_ENV_FILES="
if exist ".env" for /f "usebackq tokens=1,* delims==" %%a in (".env") do (
    if "%%a"=="COMPOSE_PATH_SEPARATOR" set "L_ENV_SEP=%%~b"
    if "%%a"=="COMPOSE_FILE" set "L_ENV_FILES=%%~b"
)
if "!L_SEP!"=="" set "L_SEP=!L_ENV_SEP!"
if "!L_SEP!"=="" set "L_SEP=;"
if "!L_FILES!"=="" set "L_FILES=!L_ENV_FILES!"
if "!L_FILES!"=="" (
    set "L_FILES=docker-compose.yml"
    if exist "docker-compose.override.yml" (
        set "L_FILES=docker-compose.yml!L_SEP!docker-compose.override.yml"
    ) else if exist "docker-compose.override.yaml" (
        set "L_FILES=docker-compose.yml!L_SEP!docker-compose.override.yaml"
    )
)
set "COMPOSE_FILE=!L_FILES!!L_SEP!backup\compose.yml"
set "COMPOSE_PATH_SEPARATOR=!L_SEP!"
exit /b 0

:DB_IPS
set "BACKUP_DB_IPS="
for %%s in (auth-db app-db profile-db team-db) do (
    for /f %%c in ('docker compose ps -q %%s 2^>nul') do (
        for /f "delims=" %%i in ('docker inspect -f "{{range .NetworkSettings.Networks}}{{.IPAddress}},{{end}}" %%c') do (
            set "BACKUP_DB_IPS=!BACKUP_DB_IPS! %%s=%%i"
        )
    )
)
exit /b 0

:PROJECT
set "L_PROJECT="
for /f "tokens=1,* delims=: " %%a in ('docker compose config 2^>nul ^| findstr /b "name:"') do (
    if "!L_PROJECT!"=="" set "L_PROJECT=%%b"
)
if "!L_PROJECT!"=="" set "L_PROJECT=%COMPOSE_PROJECT_NAME%"
if "!L_PROJECT!"=="" for %%i in ("%CD%") do set "L_PROJECT=%%~nxi"
set "L_ELSEWHERE="
for /f "delims=" %%w in ('docker ps -a --filter "label=com.docker.compose.project=!L_PROJECT!" --format "{{.Label `com.docker.compose.project.working_dir`}}" 2^>nul') do (
    if /i not "%%w"=="%CD%" set "L_ELSEWHERE=%%w"
)
set "L_VOLUMES="
for /f %%v in ('docker volume ls -q --filter "label=com.docker.compose.project=!L_PROJECT!" 2^>nul') do set "L_VOLUMES=%%v"
set "L_CONTAINERS="
for /f %%c in ('docker ps -aq --filter "label=com.docker.compose.project=!L_PROJECT!" 2^>nul') do set "L_CONTAINERS=%%c"
exit /b 0
