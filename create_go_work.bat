@echo off
setlocal

echo ========================================
echo Creating go.work
echo ========================================

del go.work 2>nul
del go.work.sum 2>nul

docker run --rm -v "%CD%:/app" -w /app golang:1.27.5-alpine3.24 sh -c "go work init ./backend/auth/auth-worker ./backend/profile-service/profile-worker ./backend/profile-service/mypage-worker ./backend/team-service/team-worker ./backend/game-service/game-upload-api ./backend/game-service/game-worker ./backend/security/sfsp ./backend/security/sfsp-docker-guard ./backend/shared ./backend/static-site-service/static-site-upload-api ./backend/static-site-service/static-site-worker ./backend/video-service/video-upload-api ./backend/video-service/video-worker ./backend/music-service/music-api"

if errorlevel 1 (
    echo ERROR: Failed to create go.work
    pause
    exit /b 1
)

type go.work

pause