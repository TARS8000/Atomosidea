import { SyntheticEvent, useEffect, useMemo, useState } from 'react';
import { Link as RouterLink, useParams } from 'react-router-dom';
import axios from 'axios';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Container,
  FormControl,
  IconButton,
  MenuItem,
  Paper,
  Select,
  SelectChangeEvent,
  Slider,
  Tooltip,
  Typography,
} from '@mui/material';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import HubIcon from '@mui/icons-material/Hub';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import PauseIcon from '@mui/icons-material/Pause';
import Replay10Icon from '@mui/icons-material/Replay10';
import Forward10Icon from '@mui/icons-material/Forward10';
import VolumeUpIcon from '@mui/icons-material/VolumeUp';
import VolumeOffIcon from '@mui/icons-material/VolumeOff';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import {
  AuroraMusic,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraMusicErrorText,
  auroraMusicPagePath,
  auroraMusicPlaylistUrl,
  formatDate,
  formatNodeId,
  isCoreMissing,
  isMusicId,
  isNodeId,
} from '../api/aurora';
import { formatTime, PlayerTrack, useMusicPlayer } from '../context/MusicPlayerContext';
import { useAuroraMusicCover } from '../components/AuroraMusicCard';

// 10 秒戻す・進める
const SKIP_SECONDS = 10;

/** プレイヤーでの、ほかの鯖の曲の ID（この鯖の曲の ID とぶつからないよう、鯖を含める）。 */
export const auroraTrackId = (node: string, id: string): string => `aurora:${node}:${id}`;

/**
 * Aurora-Link でつながっている鯖の曲のページ（/aurora/:node/music/:id）。
 * 見た目と操作はこの鯖の音楽の詳細ページ（MusicDetailPage）にそろえる。再生はサイト全体で 1 つのプレイヤー
 * （MusicPlayerContext）で行うので、ほかのページへ移っても止まらず、画面の下の再生バーに出る（曲名を押すとこのページに戻る）。
 * HLS は /api/aurora/peers/<node>/music/<id>/hls/... の決まった形だけを、ログインの情報を付けずに読む（プレイヤーが行う）。
 * 題・アーティスト・説明は相手の鯖が書いたものなので、文字としてだけ表示する（リンクにしない）。
 */
const AuroraMusicPage = () => {
  const { node = '', id = '' } = useParams<{ node: string; id: string }>();
  // URL の ID の形が違えば API を呼ばずに「見つかりません」
  const valid = isNodeId(node) && isMusicId(id);

  const [music, setMusic] = useState<AuroraMusic | null>(null);
  const [loading, setLoading] = useState(valid);
  const [error, setError] = useState('');
  const [coverFailed, setCoverFailed] = useState(false);
  // シークバーをつまんでいるあいだの位置（null なら再生位置を出す）
  const [seekValue, setSeekValue] = useState<number | null>(null);

  const player = useMusicPlayer();
  const coverSrc = useAuroraMusicCover(music);

  // 曲の情報
  useEffect(() => {
    if (!valid) return;
    const ctrl = new AbortController();
    setLoading(true);
    setError('');
    setMusic(null);
    auroraApi
      .musicTrack(node, id, ctrl.signal)
      .then((m) => setMusic(m))
      .catch((err) => {
        if (axios.isCancel(err) || ctrl.signal.aborted) return;
        setError(isCoreMissing(err) ? NOT_IN_USE_TEXT : auroraMusicErrorText(err));
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoading(false);
      });
    return () => ctrl.abort();
  }, [node, id, valid]);

  useEffect(() => {
    setCoverFailed(false);
  }, [coverSrc]);

  // プレイヤーに渡す曲（ジャケットはプレイヤーが自分で読むので coverUrl は空）
  const track = useMemo<PlayerTrack | null>(() => {
    if (!music) return null;
    const streamUrl = auroraMusicPlaylistUrl(music.node_id, music.id);
    const detailPath = auroraMusicPagePath(music.node_id, music.id);
    if (!streamUrl || !detailPath) return null;
    return {
      id: auroraTrackId(music.node_id, music.id),
      title: music.title,
      artist: music.artist,
      coverUrl: '',
      streamUrl,
      durationSeconds: music.duration_seconds,
      detailPath,
      aurora: { node: music.node_id, id: music.id, hasCover: music.has_cover },
    };
  }, [music]);

  // この曲がプレイヤーに入っているか（入っていなければ、ほかの曲が鳴っていても止めない）
  const isCurrent = !!track && player.track?.id === track.id;

  // この曲を再生中なら、曲名などの変更を再生バーとロック画面にも反映する
  const { updateTrack } = player;
  useEffect(() => {
    if (track) updateTrack(track);
  }, [track, updateTrack]);

  /** 再生・一時停止。この曲がまだ入っていなければ入れて再生する（ボタンを押した処理の中で呼ぶ。iPhone のため）。 */
  const togglePlayPause = () => {
    if (!track) return;
    if (isCurrent && !player.playError) player.togglePlayPause();
    else player.playTrack(track);
  };

  const handleSeekChange = (_event: Event, value: number | number[]) => {
    setSeekValue(value as number);
  };

  const handleSeekCommitted = (_event: Event | SyntheticEvent, value: number | number[]) => {
    player.seek(value as number);
    setSeekValue(null);
  };

  const handleQualityChange = (event: SelectChangeEvent<number>) => {
    player.setQuality(Number(event.target.value));
  };

  const backTo = isNodeId(node) ? `/aurora?kind=music&node=${node}` : '/aurora?kind=music';
  const backButton = (
    <Button component={RouterLink} to={backTo} startIcon={<ArrowBackIcon />} sx={{ mb: 2 }}>
      Aurora の一覧へ
    </Button>
  );

  if (!valid) {
    return (
      <Container>
        {backButton}
        <Alert severity="warning">見つかりません。</Alert>
      </Container>
    );
  }
  if (loading) {
    return (
      <Container sx={{ display: 'flex', justifyContent: 'center', mt: 4 }}>
        <CircularProgress />
      </Container>
    );
  }
  if (error || !music || !track) {
    return (
      <Container>
        {backButton}
        <Alert severity="error">{error || '見つかりません。'}</Alert>
      </Container>
    );
  }

  const serverName = music.node_name || formatNodeId(music.node_id);
  const duration = isCurrent ? player.duration : music.duration_seconds;
  const currentTime = isCurrent ? player.currentTime : 0;
  const playError = isCurrent ? player.playError : '';
  const shownTime = seekValue ?? currentTime;
  const isPlaying = isCurrent && player.isPlaying && !playError;
  const buffering = isCurrent && player.buffering && !playError;
  const { volume, isMuted, selectedLevel, activeLevelLabel } = player;
  const qualities = isCurrent ? player.qualities : [];
  const created = formatDate(music.created_at);
  const showCover = !!coverSrc && !coverFailed;

  return (
    <Container maxWidth="md" disableGutters sx={{ px: { xs: 0, sm: 2 } }}>
      <Box sx={{ px: { xs: 2, sm: 0 } }}>{backButton}</Box>

      <Paper sx={{ p: { xs: 2, sm: 3 }, mb: 3 }}>
        {/* ジャケット画像と曲の情報。狭い画面では縦に並ぶ */}
        <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 3, alignItems: 'center' }}>
          <Box
            sx={{
              width: { xs: '100%', sm: 240 },
              maxWidth: 320,
              aspectRatio: '1 / 1',
              mx: { xs: 'auto', sm: 0 },
              flexShrink: 0,
              borderRadius: 2,
              overflow: 'hidden',
              bgcolor: 'grey.200',
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
            }}
          >
            {showCover ? (
              <img
                src={coverSrc ?? undefined}
                alt={`${music.title} のジャケット画像`}
                onError={() => setCoverFailed(true)}
                style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }}
              />
            ) : (
              <MusicNoteIcon sx={{ fontSize: 96, color: 'grey.500' }} />
            )}
          </Box>

          <Box sx={{ flex: '1 1 240px', minWidth: 0 }}>
            <Typography variant="h5" component="h1" sx={{ wordBreak: 'break-word' }}>{music.title}</Typography>
            {music.artist && (
              <Typography variant="subtitle1" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
                {music.artist}
              </Typography>
            )}
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap', mt: 1 }}>
              <Chip
                icon={<HubIcon />}
                label={`${serverName} の曲`}
                title={formatNodeId(music.node_id)}
                sx={{ maxWidth: '100%' }}
              />
              {created && (
                <Typography variant="body2" color="text.secondary">
                  投稿日: {created}
                </Typography>
              )}
            </Box>
          </Box>
        </Box>

        {playError && <Alert severity="error" sx={{ mt: 2 }}>{playError}</Alert>}

        {/* シークバー（経過時間 / 長さ） */}
        <Box sx={{ mt: 2 }}>
          <Slider
            aria-label="再生位置"
            value={Math.min(shownTime, duration || shownTime)}
            min={0}
            max={duration > 0 ? duration : 1}
            step={0.1}
            disabled={!isCurrent || !(duration > 0) || !!playError}
            onChange={handleSeekChange}
            onChangeCommitted={handleSeekCommitted}
            valueLabelDisplay="auto"
            valueLabelFormat={(v) => formatTime(v)}
          />
          <Box sx={{ display: 'flex', justifyContent: 'space-between', mt: -1 }}>
            <Typography variant="caption" color="text.secondary">{formatTime(shownTime)}</Typography>
            <Typography variant="caption" color="text.secondary">{formatTime(duration)}</Typography>
          </Box>
        </Box>

        {/* 操作ボタン・音量・音質。狭い画面では折り返す */}
        <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 2, mt: 1 }}>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, mx: { xs: 'auto', sm: 0 } }}>
            <Tooltip title="10 秒戻す">
              <span>
                <IconButton onClick={() => player.skip(-SKIP_SECONDS)} disabled={!isCurrent || !!playError} aria-label="10 秒戻す">
                  <Replay10Icon />
                </IconButton>
              </span>
            </Tooltip>
            <Box sx={{ position: 'relative' }}>
              <IconButton
                onClick={togglePlayPause}
                aria-label={isPlaying ? '一時停止' : '再生'}
                sx={{ bgcolor: 'primary.main', color: 'primary.contrastText', width: 56, height: 56, '&:hover': { bgcolor: 'primary.dark' } }}
              >
                {isPlaying ? <PauseIcon fontSize="large" /> : <PlayArrowIcon fontSize="large" />}
              </IconButton>
              {buffering && (
                <CircularProgress size={64} thickness={2} sx={{ position: 'absolute', top: -4, left: -4, pointerEvents: 'none' }} />
              )}
            </Box>
            <Tooltip title="10 秒進める">
              <span>
                <IconButton onClick={() => player.skip(SKIP_SECONDS)} disabled={!isCurrent || !!playError} aria-label="10 秒進める">
                  <Forward10Icon />
                </IconButton>
              </span>
            </Tooltip>
          </Box>

          <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap', mx: { xs: 'auto', sm: 0 } }}>
            <IconButton onClick={player.toggleMute} aria-label={isMuted || volume === 0 ? 'ミュートを解除' : 'ミュート'}>
              {isMuted || volume === 0 ? <VolumeOffIcon /> : <VolumeUpIcon />}
            </IconButton>
            {player.volumeSettable && (
              <Slider
                aria-label="音量"
                value={isMuted ? 0 : volume}
                min={0}
                max={1}
                step={0.05}
                onChange={(_event, value) => player.setVolume(value as number)}
                sx={{ width: 100 }}
              />
            )}
            {/* 音質の選択（この曲を hls.js で再生していて、音質が 2 つ以上あるときだけ） */}
            {qualities.length > 1 && (
              <FormControl variant="standard" size="small" sx={{ minWidth: 110, ml: 1 }}>
                <Select<number>
                  value={selectedLevel}
                  onChange={handleQualityChange}
                  inputProps={{ 'aria-label': '音質' }}
                  renderValue={(value) =>
                    value === -1
                      ? `自動${activeLevelLabel ? ` (${activeLevelLabel})` : ''}`
                      : qualities.find((q) => q.level === value)?.label || ''
                  }
                >
                  <MenuItem value={-1}>自動{activeLevelLabel ? ` (${activeLevelLabel})` : ''}</MenuItem>
                  {qualities.map((q) => (
                    <MenuItem key={q.level} value={q.level}>{q.label}</MenuItem>
                  ))}
                </Select>
              </FormControl>
            )}
          </Box>
        </Box>
      </Paper>

      <Box sx={{ px: { xs: 2, sm: 0 } }}>
        {music.description && (
          <Typography variant="body1" sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
            {music.description}
          </Typography>
        )}
        <Typography variant="caption" color="text.secondary" component="p" sx={{ mt: 3 }}>
          この曲は Aurora-Link でつながっている別の鯖（{serverName}）のものです。内容はその鯖が管理しています。
        </Typography>
      </Box>
    </Container>
  );
};

export default AuroraMusicPage;
