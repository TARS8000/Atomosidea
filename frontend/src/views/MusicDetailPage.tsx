import { useState, useEffect, useMemo, SyntheticEvent } from 'react';
import { useParams, useNavigate, Link as RouterLink } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import {
  Container,
  Typography,
  Box,
  Paper,
  CircularProgress,
  Alert,
  Button,
  IconButton,
  Tooltip,
  FormControl,
  Select,
  MenuItem,
  SelectChangeEvent,
  Slider,
  Chip,
} from '@mui/material';
import EditIcon from '@mui/icons-material/Edit';
import DeleteIcon from '@mui/icons-material/Delete';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import PauseIcon from '@mui/icons-material/Pause';
import Replay10Icon from '@mui/icons-material/Replay10';
import Forward10Icon from '@mui/icons-material/Forward10';
import VolumeUpIcon from '@mui/icons-material/VolumeUp';
import VolumeOffIcon from '@mui/icons-material/VolumeOff';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import { formatTime, PlayerTrack, useMusicPlayer } from '../context/MusicPlayerContext';
import { ContentProgress } from '../api/progress';
import ProcessingProgress from '../components/ProcessingProgress';
import AdminBadge from '../components/AdminBadge';

/** GET /api/music/:id が返す曲の情報（Docs/Music.md 8 章。文字列は無ければ ""、長さは分からなければ 0）。 */
interface Music {
  id: string;
  title: string;
  artist: string;
  description: string;
  uploader_id: string;
  team_id: string;
  /** 処理状態（scanning / processing / public / error / quarantined など） */
  status: string;
  /** 処理の進み具合や失敗の理由（投稿者・管理者にだけ返る） */
  processing_details: string;
  playlist_path: string;
  cover_path: string;
  duration_seconds: number;
  /** ジャケット画像をスキャン中か */
  cover_scanning: boolean;
  created_at: string;
  /** 後処理（スキャン・変換・保存）の進み具合。処理中だけ投稿者・管理者に返る */
  progress?: ContentProgress;
}

/** GET /api/profile/:id が返す投稿者の情報（この画面では名前だけを使う）。 */
interface Uploader {
  username: string;
}

// 状態を読み直す間隔（ミリ秒）
const POLL_MS = 5000;
// スキャン・変換のあいだ、進み具合を読み直す間隔（ミリ秒）
const WORKING_POLL_MS = 3000;
// 曲が公開されたあと、ジャケット画像のスキャンが終わるのを待って読み直す最大の回数（5 秒 × 60 回 = 5 分）
const MAX_COVER_POLLS = 60;
// 10 秒戻す・進める
const SKIP_SECONDS = 10;

/** scanning と processing のあいだは処理中。それ以外は終端（Docs/Music.md 4 章）。 */
const isWorking = (status: string) => status === 'scanning' || status === 'processing';

/** サーバーが返したパスを、この曲の API の下（/api/music/...）のものだけ使う。それ以外は空にする。 */
const musicApiPath = (path: string | null | undefined): string =>
  typeof path === 'string' && path.startsWith('/api/music/') ? path : '';

/** 処理に失敗した曲の説明文。理由が返っていればそれを添える。 */
const failureMessage = (music: Music): string => {
  const reason = music.processing_details || music.status;
  if (music.status === 'quarantined') {
    return `安全でない可能性があるファイルと判定されたため、公開できません（${reason}）。`;
  }
  return `曲の処理に失敗しました: ${reason}`;
};

/**
 * 音楽の詳細（プレイヤー）ページ（/music/:id）。
 * 曲の情報を読み、スキャン・変換が終わるまで 3 秒ごとに読み直す（投稿者・管理者には進み具合を出す）。公開済みになったら、ジャケット画像・再生・シーク・
 * 10 秒戻す／進める・音量・音質の選択を出す。再生はサイト全体で 1 つのプレイヤー（MusicPlayerContext）で行うので、
 * ほかのページへ移っても止まらない（画面の下の再生バーに出る）。ほかの曲を再生中にこのページを開いても、
 * 再生ボタンを押すまではその曲を止めない。
 * 投稿者本人と管理者には編集・削除のボタンを出す（実際の権限はバックエンドが確かめる）。
 */
const MusicDetailPage = () => {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const { user, token } = useAuth();

  const [music, setMusic] = useState<Music | null>(null);
  const [uploader, setUploader] = useState<Uploader | null>(null);
  // 最初の読み込みが終わるまで true
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [deleting, setDeleting] = useState(false);

  // サイト全体の音楽プレイヤー
  const player = useMusicPlayer();
  // シークバーをつまんでいるあいだの位置（null なら再生位置を出す）
  const [seekValue, setSeekValue] = useState<number | null>(null);

  // ジャケット画像を読めなかったとき（代わりの絵を出す）
  const [coverFailed, setCoverFailed] = useState(false);

  // 表示に使うストリームとジャケットの URL
  const streamUrl = music
    ? musicApiPath(music.playlist_path) || `/api/music/${encodeURIComponent(music.id)}/stream/playlist.m3u8`
    : '';
  const coverUrl = music ? musicApiPath(music.cover_path) : '';

  // --- [1] 曲の情報の読み込みと、処理中の読み直し ---
  useEffect(() => {
    if (!id) return;
    let cancelled = false;
    let timer: number | undefined;
    let loadedOnce = false;
    let coverPolls = 0;
    const controller = new AbortController();

    setLoading(true);
    setError('');
    setMusic(null);

    // 曲の情報を読み、処理中なら 3 秒後、ジャケットのスキャン中なら 5 秒後にもう一度読む
    const load = async () => {
      try {
        const res = await axios.get<Music>(`/api/music/${encodeURIComponent(id)}`, { signal: controller.signal });
        if (cancelled) return;
        const data = res.data;
        loadedOnce = true;
        setMusic(data);
        setError('');
        setLoading(false);

        if (isWorking(data.status)) {
          timer = window.setTimeout(load, WORKING_POLL_MS);
        } else if (data.cover_scanning && coverPolls < MAX_COVER_POLLS) {
          // 公開済みでも、ジャケット画像のスキャン中は終わるまで読み直して画像を差し替える
          coverPolls++;
          timer = window.setTimeout(load, POLL_MS);
        }
      } catch (err) {
        if (cancelled || axios.isCancel(err)) return;
        console.error('Failed to fetch music details:', err);
        const status = axios.isAxiosError(err) ? err.response?.status : undefined;
        if (status === 404) {
          // 非公開・チーム限定で見られない曲も 404 になる
          setMusic(null);
          setError('曲が見つからないか、閲覧する権限がありません。');
          setLoading(false);
        } else if (!loadedOnce) {
          setError('曲の情報の読み込みに失敗しました。');
          setLoading(false);
        } else {
          // 一度読めたあとの一時的な失敗は、表示をそのままにして次の回で読み直す
          timer = window.setTimeout(load, POLL_MS);
        }
      }
    };
    load();

    // アンマウント・ID が変わったときに読み込みとタイマーを止める
    return () => {
      cancelled = true;
      controller.abort();
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [id]);

  // --- [2] 投稿者の名前の読み込み（投稿者が変わったときだけ。失敗しても曲の表示は続ける） ---
  const uploaderId = music?.uploader_id;
  useEffect(() => {
    setUploader(null);
    if (!uploaderId) return;
    let cancelled = false;
    axios
      .get<Uploader>(`/api/profile/${encodeURIComponent(uploaderId)}`)
      .then((res) => {
        if (!cancelled) setUploader(res.data);
      })
      .catch((e) => console.error('Failed to fetch uploader details:', e));
    return () => {
      cancelled = true;
    };
  }, [uploaderId]);

  // ジャケット画像が変わったら、読めなかった印を消す
  useEffect(() => {
    setCoverFailed(false);
  }, [coverUrl]);

  // --- [3] プレイヤーに渡す曲（公開済みのときだけ） ---
  const musicStatus = music?.status;
  const musicTitle = music?.title;
  const musicArtist = music?.artist;
  const musicId = music?.id;
  const durationSeconds = music?.duration_seconds || 0;
  const track = useMemo<PlayerTrack | null>(() => (
    musicStatus === 'public' && musicId && streamUrl
      ? { id: musicId, title: musicTitle || '', artist: musicArtist || '', coverUrl, streamUrl, durationSeconds }
      : null
  ), [musicStatus, musicId, musicTitle, musicArtist, coverUrl, streamUrl, durationSeconds]);

  // この曲がプレイヤーに入っているか（入っていなければ、ほかの曲が鳴っていても止めない）
  const isCurrent = !!track && player.track?.id === track.id;

  // この曲を再生中なら、曲名・ジャケットの変更（編集・ジャケットのスキャン完了）を再生バーとロック画面にも反映する
  const { updateTrack } = player;
  useEffect(() => {
    if (track) updateTrack(track);
  }, [track, updateTrack]);

  // --- プレイヤーの操作 ---

  /** 長さ（この曲を再生中なら <audio> の値、そうでなければ API の duration_seconds）。 */
  const duration = isCurrent ? player.duration : durationSeconds;
  const currentTime = isCurrent ? player.currentTime : 0;
  const playError = isCurrent ? player.playError : '';

  /** 再生・一時停止。この曲がまだ入っていなければ入れて再生する（ボタンを押した処理の中で呼ぶ。iPhone のため）。 */
  const togglePlayPause = () => {
    if (!track) return;
    if (isCurrent && !player.playError) {
      player.togglePlayPause();
    } else {
      player.playTrack(track);
    }
  };

  /** シークバーをつまんでいるあいだは表示だけ動かす。 */
  const handleSeekChange = (_event: Event, value: number | number[]) => {
    setSeekValue(value as number);
  };

  /** シークバーを離したら、その位置へ移る。 */
  const handleSeekCommitted = (_event: Event | SyntheticEvent, value: number | number[]) => {
    player.seek(value as number);
    setSeekValue(null);
  };

  /** 音質を選ぶ。-1 は自動。曲が途切れないよう、次のセグメントから切り替える。 */
  const handleQualityChange = (event: SelectChangeEvent<number>) => {
    player.setQuality(Number(event.target.value));
  };

  /** 確認のあと曲を削除し、トップページへ戻る。 */
  const handleDelete = async () => {
    if (!music || !window.confirm(`「${music.title}」を削除しますか？この操作は取り消せません。`)) return;
    setDeleting(true);
    try {
      await axios.delete(`/api/music/${encodeURIComponent(music.id)}`, { headers: { Authorization: `Bearer ${token}` } });
      // 消した曲を再生中なら止める
      if (player.track?.id === music.id) player.stop();
      navigate('/');
    } catch (err) {
      console.error('Failed to delete music:', err);
      setError('曲の削除に失敗しました。');
      setDeleting(false);
    }
  };

  // --- 表示 ---

  if (loading) {
    return (
      <Container sx={{ display: 'flex', justifyContent: 'center', mt: 4 }}>
        <CircularProgress />
      </Container>
    );
  }
  if (!music) {
    return <Container><Alert severity="error">{error || '曲が見つかりません。'}</Alert></Container>;
  }

  // 投稿者本人または管理者なら編集・削除を出す（表示だけ。実際の権限はバックエンドが確かめる）
  const canEdit = !!user && (String(user.userID) === String(music.uploader_id) || user.isAdmin);

  // 編集・削除のボタン（処理中・失敗の曲も消せるよう、どの表示でも使う）
  const ownerActions = canEdit && (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
      {music.status === 'public' && (
        <Button component={RouterLink} to={`/edit-music/${music.id}`} variant="outlined" startIcon={<EditIcon />}>
          編集
        </Button>
      )}
      <Button variant="contained" color="error" startIcon={<DeleteIcon />} onClick={handleDelete} disabled={deleting}>
        削除
      </Button>
    </Box>
  );

  // スキャン・変換の待ち表示（progress があれば段階と %、無ければ status に応じた文言）
  if (isWorking(music.status)) {
    const message = music.status === 'scanning'
      ? 'セキュリティスキャンを実行中...'
      : music.processing_details || '曲を再生できる形に変換中...';
    return (
      <Container maxWidth="md" sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', mt: 4, gap: 1, textAlign: 'center' }}>
        <Typography variant="h6" sx={{ wordBreak: 'break-word' }}>{music.title}</Typography>
        <ProcessingProgress progress={music.progress} fallback={message} hint="しばらくお待ちください..." />
        {error && <Alert severity="error">{error}</Alert>}
        <Box sx={{ mt: 2 }}>{ownerActions}</Box>
      </Container>
    );
  }

  // 処理の失敗（public 以外の終端）
  if (music.status !== 'public') {
    return (
      <Container maxWidth="md">
        <Alert severity="error" sx={{ mb: 2, wordBreak: 'break-word' }}>{failureMessage(music)}</Alert>
        {error && <Alert severity="error" sx={{ mb: 2 }}>{error}</Alert>}
        {ownerActions}
      </Container>
    );
  }

  const shownTime = seekValue ?? currentTime;
  // 再生の状態（この曲がプレイヤーに入っているときだけ。音量はサイト全体で共通）
  const isPlaying = isCurrent && player.isPlaying;
  const buffering = isCurrent && player.buffering;
  const { volume, isMuted, selectedLevel, activeLevelLabel } = player;
  const qualities = isCurrent ? player.qualities : [];
  const createdAt = new Date(music.created_at);
  const showCover = !!coverUrl && !coverFailed;

  return (
    <Container maxWidth="md" disableGutters sx={{ px: { xs: 0, sm: 2 } }}>
      {error && <Alert severity="error" sx={{ mb: 2 }}>{error}</Alert>}

      <Paper sx={{ p: { xs: 2, sm: 3 }, mb: 3 }}>
        {/* ジャケット画像と曲の情報。狭い画面では縦に並ぶ */}
        <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 3, alignItems: 'center' }}>
          <Box
            sx={{
              position: 'relative',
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
                src={coverUrl}
                alt={`${music.title} のジャケット画像`}
                onError={() => setCoverFailed(true)}
                style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }}
              />
            ) : (
              <MusicNoteIcon sx={{ fontSize: 96, color: 'grey.500' }} />
            )}
            {music.cover_scanning && (
              <Chip
                size="small"
                icon={<CircularProgress size={12} />}
                label="ジャケット画像を確認中"
                sx={{ position: 'absolute', bottom: 8, left: 8, bgcolor: 'rgba(255,255,255,0.9)' }}
              />
            )}
          </Box>

          <Box sx={{ flex: '1 1 240px', minWidth: 0 }}>
            <Typography variant="h5" component="h1" sx={{ wordBreak: 'break-word' }}>{music.title}</Typography>
            {music.artist && (
              <Typography variant="subtitle1" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
                {music.artist}
              </Typography>
            )}
            <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
              投稿者: {uploader?.username || 'Unknown User'}
              <AdminBadge userId={music.uploader_id} />
              {!Number.isNaN(createdAt.getTime()) && ` | 投稿日: ${createdAt.toLocaleDateString()}`}
            </Typography>
            {ownerActions && <Box sx={{ mt: 2 }}>{ownerActions}</Box>}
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

      {/* 説明文 */}
      {music.description && (
        <Typography variant="body1" sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word', px: { xs: 2, sm: 0 } }}>
          {music.description}
        </Typography>
      )}
    </Container>
  );
};

export default MusicDetailPage;
