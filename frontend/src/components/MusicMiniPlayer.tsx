import { useEffect, useState } from 'react';
import { Link as RouterLink, useLocation } from 'react-router-dom';
import { Box, CircularProgress, IconButton, LinearProgress, Paper, Tooltip, Typography } from '@mui/material';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import PauseIcon from '@mui/icons-material/Pause';
import CloseIcon from '@mui/icons-material/Close';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import { formatTime, trackDetailPath, useMusicPlayer } from '../context/MusicPlayerContext';

// 再生バーの高さ（px。進み具合の線 3px を含む）。本文の下にこの分の余白を取り、バーが本文に重ならないようにする
const BAR_HEIGHT = 67;

/**
 * 画面の下に出す再生バー（Docs/Music.md 10 章）。
 * 曲がプレイヤーに入っているあいだ、サイトのどのページにも出す。ただし、その曲の詳細ページでは
 * 同じ操作が上に大きく出ているので出さない。曲名を押すと詳細ページ（ほかの鯖の曲は Aurora の詳細ページ）へ移り、× で止めてバーを消す。
 */
const MusicMiniPlayer = () => {
  const { pathname } = useLocation();
  const { track, isPlaying, buffering, currentTime, duration, playError, togglePlayPause, stop } = useMusicPlayer();
  const [coverFailed, setCoverFailed] = useState(false);

  // ジャケット画像が変わったら、読めなかった印を消す
  const coverUrl = track?.coverUrl || '';
  useEffect(() => {
    setCoverFailed(false);
  }, [coverUrl]);

  if (!track) return null;
  // 曲名から開く詳細ページ（ほかの鯖の曲は /aurora/<ノード ID>/music/<曲の ID>）
  const detailPath = trackDetailPath(track);
  if (pathname === detailPath || (!track.detailPath && pathname === `/music/${track.id}`)) return null;

  const progress = duration > 0 ? Math.min(100, (currentTime / duration) * 100) : 0;
  const subtitle = playError || track.artist;

  return (
    <>
      {/* 本文の下の余白（バーの高さ＋iPhone の下の余白） */}
      <Box aria-hidden sx={{ height: `calc(${BAR_HEIGHT}px + env(safe-area-inset-bottom))` }} />

      <Paper
        component="section"
        aria-label="再生中の曲"
        elevation={8}
        square
        sx={{
          position: 'fixed',
          left: 0,
          right: 0,
          bottom: 0,
          zIndex: (theme) => theme.zIndex.appBar,
          pb: 'env(safe-area-inset-bottom)',
        }}
      >
        <LinearProgress variant="determinate" value={progress} aria-label="再生位置" sx={{ height: 3 }} />
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 1.5, px: 1.5, height: BAR_HEIGHT - 3, maxWidth: 'lg', mx: 'auto' }}>
          {/* ジャケット画像と曲名。押すと詳細ページへ */}
          <Box
            component={RouterLink}
            to={detailPath}
            sx={{ display: 'flex', alignItems: 'center', gap: 1.5, flex: 1, minWidth: 0, color: 'inherit', textDecoration: 'none' }}
          >
            <Box
              sx={{
                width: 44,
                height: 44,
                flexShrink: 0,
                borderRadius: 1,
                overflow: 'hidden',
                bgcolor: 'grey.200',
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'center',
              }}
            >
              {coverUrl && !coverFailed ? (
                <img
                  src={coverUrl}
                  alt=""
                  onError={() => setCoverFailed(true)}
                  style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }}
                />
              ) : (
                <MusicNoteIcon sx={{ color: 'grey.500' }} />
              )}
            </Box>
            <Box sx={{ minWidth: 0 }}>
              <Typography variant="body2" noWrap sx={{ fontWeight: 600 }}>{track.title}</Typography>
              {subtitle && (
                <Typography variant="caption" noWrap component="div" color={playError ? 'error' : 'text.secondary'}>
                  {subtitle}
                </Typography>
              )}
            </Box>
          </Box>

          {/* 経過時間 / 長さ（広い画面だけ） */}
          <Typography variant="caption" color="text.secondary" sx={{ display: { xs: 'none', sm: 'block' }, whiteSpace: 'nowrap' }}>
            {formatTime(currentTime)} / {formatTime(duration)}
          </Typography>

          <Box sx={{ position: 'relative', flexShrink: 0 }}>
            <IconButton onClick={togglePlayPause} disabled={!!playError} aria-label={isPlaying ? '一時停止' : '再生'}>
              {isPlaying ? <PauseIcon /> : <PlayArrowIcon />}
            </IconButton>
            {buffering && (
              <CircularProgress size={40} thickness={2} sx={{ position: 'absolute', top: 0, left: 0, pointerEvents: 'none' }} />
            )}
          </Box>
          <Tooltip title="閉じる">
            <IconButton onClick={stop} aria-label="再生を止めて閉じる" sx={{ flexShrink: 0 }}>
              <CloseIcon />
            </IconButton>
          </Tooltip>
        </Box>
      </Paper>
    </>
  );
};

export default MusicMiniPlayer;
