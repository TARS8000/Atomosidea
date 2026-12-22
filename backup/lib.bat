@echo off
rem Helpers for backup.bat and restore.bat (Windows). Mac / Linux: backup/lib.sh.
rem   call backup\lib.bat COMPOSE   COMPOSE_FILE = this site's compose files (+ backup\compose.yml)
rem   call backup\lib.bat DB_IPS    BACKUP_DB_IPS = IPs of this site's DB containers (backup/tool.sh connects only to these)
rem   call backup\lib.bat PROJECT   L_PROJECT = compose project name, L_ELSEWHERE = a folder where another site's DB
rem                                 uses it, L_CONTAINERS / L_VOLUMES = this project's DB containers / volumes
rem   call backup\lib.bat RUNNING SVC  L_RUNNING = 1 if this site's service SVC is running (else not defined)
rem The caller must use "setlocal EnableDelayedExpansion" and run in the top folder of the site.
goto %~1

:COMPOSE
rem 1. If this site's auth-db is running, use the files docker compose really used (its config_files label).
rem 2. Otherwise the same order as docker compose: COMPOSE_FILE in the environment, then in .env, then the first of
rem    compose.yaml / compose.yml / docker-compose.yml / docker-compose.yaml and the first of
rem    compose.override.yml / compose.override.yaml / docker-compose.override.yml / docker-compose.override.yaml.
rem If the override is dropped, a site with renamed networks or volumes can reach another site's DB on the same
rem machine, or read an empty edge volume.
set "L_SEP=%COMPOSE_PATH_SEPARATOR%"
set "L_FILES=%COMPOSE_FILE%"
call :ENV_VALUE COMPOSE_PATH_SEPARATOR
if "!L_SEP!"=="" set "L_SEP=!L_VALUE!"
if "!L_SEP!"=="" set "L_SEP=;"
call :ENV_VALUE COMPOSE_FILE
if "!L_FILES!"=="" set "L_FILES=!L_VALUE!"
if "!L_FILES!"=="" (
    for %%f in (compose.yaml compose.yml docker-compose.yml docker-compose.yaml) do (
        if "!L_FILES!"=="" if exist "%%f" set "L_FILES=%%f"
    )
    if "!L_FILES!"=="" set "L_FILES=docker-compose.yml"
    set "L_OVR="
    for %%f in (compose.override.yml compose.override.yaml docker-compose.override.yml docker-compose.override.yaml) do (
        if "!L_OVR!"=="" if exist "%%f" set "L_OVR=%%f"
    )
    if not "!L_OVR!"=="" set "L_FILES=!L_FILES!!L_SEP!!L_OVR!"
)
set "BACKUP_FILES_FROM=guess"
set "BACKUP_BASE_FILES=!L_FILES!"
call :PROJECT_NAME
for /f %%c in ('docker ps -q --filter "label=com.docker.compose.project=!L_PROJECT!" --filter "label=com.docker.compose.service=auth-db" 2^>nul') do (
    for /f "delims=" %%w in ('docker inspect -f "{{index .Config.Labels `com.docker.compose.project.working_dir`}}" %%c 2^>nul') do (
        if /i "%%w"=="%CD%" (
            for /f "delims=" %%l in ('docker inspect -f "{{index .Config.Labels `com.docker.compose.project.config_files`}}" %%c 2^>nul') do (
                set "L_USED=%%l"
                set "L_FILES=!L_USED:,=%L_SEP%!"
                set "BACKUP_FILES_FROM=label"
            )
        )
    )
)
set "BACKUP_BASE_FILES=!L_FILES!"
set "COMPOSE_FILE=!L_FILES!!L_SEP!backup\compose.yml"
set "COMPOSE_PATH_SEPARATOR=!L_SEP!"
exit /b 0

:ENV_VALUE
rem L_VALUE = the value of %1 in .env (like docker compose: "export ", spaces around =, quotes)
set "L_VALUE="
if not exist ".env" exit /b 0
for /f "usebackq tokens=1,* delims==" %%a in (".env") do (
    set "L_K=%%a"
    set "L_K=!L_K:export =!"
    set "L_K=!L_K: =!"
    if "!L_K!"=="%~1" (
        set "L_VALUE="
        for /f "tokens=*" %%v in ("%%b") do set "L_VALUE=%%~v"
    )
)
exit /b 0

:PROJECT_NAME
rem L_PROJECT = this site's compose project name (asks docker compose, with BACKUP_BASE_FILES)
set "L_PROJECT="
set "L_SAVED_FILE=%COMPOSE_FILE%"
set "COMPOSE_FILE=!BACKUP_BASE_FILES!"
for /f "tokens=1,* delims=: " %%a in ('docker compose config 2^>nul ^| findstr /b "name:"') do (
    if "!L_PROJECT!"=="" set "L_PROJECT=%%b"
)
set "COMPOSE_FILE=!L_SAVED_FILE!"
if "!L_PROJECT!"=="" set "L_PROJECT=%COMPOSE_PROJECT_NAME%"
if "!L_PROJECT!"=="" (
    call :ENV_VALUE COMPOSE_PROJECT_NAME
    set "L_PROJECT=!L_VALUE!"
)
if "!L_PROJECT!"=="" for %%i in ("%CD%") do set "L_PROJECT=%%~nxi"
exit /b 0

:RUNNING
rem docker compose prints LF-only lines, and "findstr /x" (and "$") does not match a line without CR, so it never
rem found a running service. "for /f" splits on LF (and drops a CR), so compare each name here instead.
rem Like "docker compose ps" everywhere, this uses COMPOSE_FILE / COMPOSE_PROJECT_NAME from the environment or .env.
set "L_RUNNING="
for /f "delims=" %%s in ('docker compose ps --status running --services 2^>nul') do (
    if "%%s"=="%~2" set "L_RUNNING=1"
)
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
rem Only the DB services' containers are looked at (the monitoring service, mon-*, is started from another folder
rem with the same .env, so it has the same project name)
call :PROJECT_NAME
set "L_ELSEWHERE="
set "L_CONTAINERS="
for %%s in (auth-db app-db profile-db team-db) do (
    for /f "tokens=1,*" %%c in ('docker ps -a --filter "label=com.docker.compose.project=!L_PROJECT!" --filter "label=com.docker.compose.service=%%s" --format "{{.ID}} {{.Label `com.docker.compose.project.working_dir`}}" 2^>nul') do (
        set "L_CONTAINERS=%%c"
        if /i not "%%d"=="%CD%" set "L_ELSEWHERE=%%d"
    )
)
set "L_VOLUMES="
for %%v in (auth_db_data app_db_data profile_db_data team_db_data aurora_edge_data) do (
    for /f %%n in ('docker volume ls -q --filter "label=com.docker.compose.project=!L_PROJECT!" --filter "label=com.docker.compose.volume=%%v" 2^>nul') do set "L_VOLUMES=%%n"
)
exit /b 0
