@echo off
setlocal
cd /d "%~dp0"
cls
rem ---------------------------------------------------------------------------
rem Deletes ALL music files: every object in the 'music' bucket (HLS audio
rem segments and cover images) of the single MinIO container (atmosidea-minio),
rem and empties the ffmpeg scratch directory backend\music-service\upload_workdir
rem (music\ is recreated empty).
rem Files only - rows in public.music (app-db) are NOT touched.
rem Runs against the RUNNING stack (docker exec); MinIO root credentials come
rem from the container's environment (.env).
rem ---------------------------------------------------------------------------
echo =================================================
echo =           Music Storage Cleanup Script        =
echo =================================================
echo.
echo This script will permanently delete all uploaded music files
echo and cover images:
echo   1. Every object in the MinIO 'music' bucket (container: atmosidea-minio).
echo   2. Leftovers in the scratch directory 'backend\music-service\upload_workdir'.
echo.
echo Warning: This action is irreversible. It only deletes the files,
echo          and does not update the database records (music table in app-db).
echo.
echo NOTE: The container 'atmosidea-minio' must be running.
echo       Do not run this while a music upload / conversion is in progress.
echo.

set /p "are_you_sure=Are you sure you want to delete all music files? (y/n): "
if /i not "%are_you_sure%"=="y" (
    echo Cleanup canceled.
    pause
    goto :eof
)

set "_RUNNING="
for /f "delims=" %%S in ('docker inspect -f "{{.State.Running}}" atmosidea-minio 2^>nul') do set "_RUNNING=%%S"
if /i not "%_RUNNING%"=="true" (
    echo.
    echo ERROR: container 'atmosidea-minio' is not running. Start the stack with start.bat first.
    pause
    goto :eof
)

echo.
echo Step 1: Deleting all objects from the MinIO 'music' bucket...
docker exec atmosidea-minio sh -c "export MC_HOST_local=http://$MINIO_ROOT_USER:$MINIO_ROOT_PASSWORD@localhost:9000; mc rm --recursive --force local/music"
if errorlevel 1 (
    echo   - FAILED to delete music files from MinIO.
    pause
    goto :eof
)
echo   - All music and cover objects have been deleted.

echo.
echo Step 2: Cleaning up the 'backend\music-service\upload_workdir' scratch directory...
if exist "backend\music-service\upload_workdir\music" rmdir /S /Q "backend\music-service\upload_workdir\music"
mkdir "backend\music-service\upload_workdir\music"
echo   - Scratch directory has been emptied.

echo.
echo =================================================
echo =           Music Storage Cleanup Complete!     =
echo =================================================
pause
