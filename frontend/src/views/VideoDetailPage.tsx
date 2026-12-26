import { useState, useEffect, useRef } from 'react';
import { useParams, useNavigate, Link as RouterLink, useLocation } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import {
  Container,
  Typography,
  Box,
  Alert,
  Button,
  IconButton,
  Tooltip,
  FormControl,
  Select,
  MenuItem,
  SelectChangeEvent,
  Slider,
  LinearProgress,
  styled,
  useMediaQuery,
} from '@mui/material';
import EditIcon from '@mui/icons-material/Edit';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import PauseIcon from '@mui/icons-material/Pause';
import VolumeUpIcon from '@mui/icons-material/VolumeUp';
import VolumeOffIcon from '@mui/icons-material/VolumeOff';
import FullscreenIcon from '@mui/icons-material/Fullscreen';
import FullscreenExitIcon from '@mui/icons-material/FullscreenExit';
import Hls from 'hls.js';
import { ContentProgress, formatEta, progressPercent } from '../api/progress';
import ProcessingProgress from '../components/ProcessingProgress';
import ShareLinkPanel from '../components/ShareLinkPanel';
import { detailApiUrl, shareTokenFromSearch } from '../api/shareLink';
import AdminBadge from '../components/AdminBadge';

// --- 独自プレイヤーコントロール用のスタイル付きコンポーネント ---
// 動画の下端に重ねて表示する半透明のコントロールバー。opacity で表示/非表示を切り替える。
const ControlBar = styled(Box)(({ theme }) => ({
  position: 'absolute',
  bottom: 0,
  left: 0,
  right: 0,
  display: 'flex',
  alignItems: 'center',
  padding: theme.spacing(1, 2),
  background: 'rgba(0, 0, 0, 0.6)',
  transition: 'opacity 0.3s',
  // スマホでは余白を詰めて、狭い幅にボタンとシークバーを収める
  [theme.breakpoints.down('sm')]: {
    padding: theme.spacing(0.5, 0.5),
  },
}));

// 再生位置・総時間を表示する白文字のテキスト
const TimeText = styled(Typography)(({ theme }) => ({
  color: 'white',
  minWidth: '50px',
  textAlign: 'center',
  [theme.breakpoints.down('sm')]: {
    minWidth: '40px',
    fontSize: '0.75rem',
  },
}));

// Safari の接頭辞付きフルスクリーン API。iPhone は video 要素の webkitEnterFullscreen だけが使える
type WebkitDocument = Document & { webkitFullscreenElement?: Element | null; webkitExitFullscreen?: () => void; webkitFullscreenEnabled?: boolean };
type WebkitElement = HTMLElement & { webkitRequestFullscreen?: () => void };
type WebkitVideoElement = HTMLVideoElement & { webkitEnterFullscreen?: () => void };
const fullscreenElement = () => document.fullscreenElement ?? (document as WebkitDocument).webkitFullscreenElement ?? null;

/** GET /api/videos/:id が返す動画情報（この画面で使う項目のみ）。 */
interface Video {
  id: string;
  title: string;
  description: string;
  filename: string;
  uploader_id: string;
  created_at: string;
  /** 処理状態（scanning / processing / public / error など） */
  status: string;
  /** 処理中の進捗説明や失敗理由（公開後に一部の画質を作れなかったときもここに入る） */
  processing_details: string | null;
  /** 後処理の進み具合（処理中だけ。公開後に残りの画質を足している間も入る） */
  progress?: ContentProgress;
  /** リンク限定（共有リンクを知っている人だけが見られる）か */
  is_private?: boolean;
  /** 共有リンクのトークン（投稿者本人にだけ返る） */
  share_token?: string;
}

/** GET /api/profile/:id が返す投稿者情報（この画面では名前だけを使う）。 */
interface Uploader {
  username: string;
}

// これ以上変化しない状態。'failed' / 'invalid' はスキャン結果がそのまま入る。
// ただし public でも progress があるあいだ（残りの画質を足している間）はポーリングを続ける。
const TERMINAL_STATUSES = ['public', 'error', 'failed', 'invalid', 'rejected', 'quarantined'];

// 処理中に詳細を取り直す間隔（ミリ秒）と、取得に失敗したときに次を試すまでの間隔
const POLL_INTERVAL_MS = 3000;
const POLL_RETRY_MS = 10000;

/** 公開済みで、残りの画質を変換・アップロードしている最中か。 */
const isEnhancing = (v: Video | null) => !!v && v.status === 'public' && !!v.progress;

// 秒数を「MM:SS」形式の文字列にする（60分以上は分の桁が増える）
const formatTime = (timeInSeconds: number) => {
  const minutes = Math.floor(timeInSeconds / 60);
  const seconds = Math.floor(timeInSeconds % 60);
  return `${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`;
};

/**
 * 動画詳細ページ。
 * 動画情報を取得し、処理が終わるまで 3 秒ごとにポーリングする（段階・% は ProcessingProgress で出す）。
 * 公開状態になったら HLS.js で再生し、独自のコントロールバー（再生/シーク/音量/画質/フルスクリーン）を表示する。
 * 公開後に残りの画質を足している間も帯で進み具合を出し、終わったら読み直せるようにする。
 * 投稿者本人または管理者には編集・削除ボタンを表示する。
 */
const VideoDetailPage = () => {
  const { id } = useParams<{ id: string }>();
  const location = useLocation();
  // 共有リンク（?share=）で開かれたときのトークン。詳細 API にそのまま渡す
  const shareToken = shareTokenFromSearch(location.search);

  const [video, setVideo] = useState<Video | null>(null);
  const [uploader, setUploader] = useState<Uploader | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const { user, token } = useAuth();
  const navigate = useNavigate();

  // フルスクリーン対象のコンテナ、video 要素、HLS インスタンスへの参照
  const videoContainerRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const hlsRef = useRef<Hls | null>(null);
  // 一度でも再生したか（高画質が足されたときに黙って読み直してよいかの判断に使う）
  const hasPlayedRef = useRef(false);
  // 読み直したあとに戻す再生位置と、再生を続けるか
  const resumeRef = useRef<{ time: number; play: boolean } | null>(null);
  // 増やすと HLS を作り直す
  const [playerKey, setPlayerKey] = useState(0);
  // 再生中に高画質が足された（読み直しボタンを出す）
  const [hqReady, setHqReady] = useState(false);

  // プレイヤーの状態
  const [isPlaying, setIsPlaying] = useState(false);
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [volume, setVolume] = useState(1);
  const [isMuted, setIsMuted] = useState(false);
  const [isFullscreen, setIsFullscreen] = useState(false);
  const [controlsVisible, setControlsVisible] = useState(true);
  // タッチ端末（ホバーできない）では、マウスの出入りで隠さずコントロールバーを常に出す
  const isTouchDevice = useMediaQuery('(hover: none)');

  // HLS の画質選択の状態（level -1 は「自動」を表す）
  const [availableQualities, setAvailableQualities] = useState<{ level: number, label: string }[]>([]);
  const [currentQuality, setCurrentQuality] = useState<number | 'auto'>('auto');
  const [activeQualityLabel, setActiveQualityLabel] = useState('');

  // --- [1] 動画情報の取得 ---
  // 処理中（status が終端でない、または progress がある）のあいだは 3 秒ごとに取り直す。
  // 前の取得が終わってから次を予約するので、応答が遅くても取得が重ならない。
  useEffect(() => {
    // ID が未確定の場合は API リクエストを発行しない (404防止)
    if (!id) return;

    let cancelled = false;
    let timer: number | null = null;
    // 一度でも取得できたか（取得できた後の一時的な失敗では画面を消さずに取り直す）
    let fetchedOnce = false;

    const schedule = (ms: number) => {
      if (!cancelled) timer = window.setTimeout(fetchDetails, ms);
    };

    const fetchDetails = async () => {
      try {
        const videoRes = await axios.get<Video>(detailApiUrl('videos', id, shareToken));
        if (cancelled) return;
        const v = videoRes.data;
        fetchedOnce = true;
        setVideo(v);
        setLoading(false);
        // 終端の状態で、進み具合も無ければ（残りの画質の追加も終わっていれば）止める
        if (!TERMINAL_STATUSES.includes(v.status) || v.progress) {
          schedule(POLL_INTERVAL_MS);
        }
      } catch (err) {
        if (cancelled) return;
        console.error('Failed to fetch video details:', err);
        // 非公開・チーム限定で閲覧権限が無い動画も 404 になる
        if (axios.isAxiosError(err) && err.response?.status === 404) {
          setError('動画が見つからないか、閲覧する権限がありません。');
          setLoading(false);
        } else if (fetchedOnce) {
          // 表示できている動画は消さず、少し待って取り直す
          schedule(POLL_RETRY_MS);
        } else {
          setError('詳細の読み込みに失敗しました。');
          setLoading(false);
        }
      }
    };

    fetchDetails();

    // アンマウント時・ID 変更時にタイマーを止める
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [id, shareToken]);

  // 投稿者のプロフィールを取得する（失敗しても動画の表示は続ける）。ポーリングのたびには取らない
  const uploaderId = video?.uploader_id;
  useEffect(() => {
    if (uploaderId == null) return;
    let cancelled = false;
    axios.get(`/api/profile/${uploaderId}`)
      .then((res) => { if (!cancelled) setUploader(res.data); })
      .catch((e) => console.error('Failed to fetch uploader details:', e));
    return () => { cancelled = true; };
  }, [uploaderId]);

  // --- [1.5] 残りの画質の追加が終わったときの扱い ---
  // hls.js は再生を始めるときにマスタープレイリストを読むだけなので、足された画質は読み直すまで使えない。
  // まだ再生していなければ黙って読み直し、再生中なら「読み直す」ボタンを出す（勝手に読み直すと再生が途切れる）。
  const enhancing = isEnhancing(video);
  const wasEnhancingRef = useRef(false);
  useEffect(() => {
    if (wasEnhancingRef.current && !enhancing && video?.status === 'public') {
      if (hasPlayedRef.current) {
        setHqReady(true);
      } else {
        resumeRef.current = null;
        setPlayerKey((k) => k + 1);
      }
    }
    wasEnhancingRef.current = enhancing;
  }, [enhancing, video?.status]);

  /** 今の再生位置を保ったまま、マスタープレイリストを読み直す（高画質が足されたあと用）。 */
  const reloadWithNewQualities = () => {
    const el = videoRef.current;
    resumeRef.current = el ? { time: el.currentTime, play: !el.paused } : null;
    setHqReady(false);
    setPlayerKey((k) => k + 1);
  };

  // --- [2] HLS.js のセットアップ ---
  useEffect(() => {
    // 公開済みで video 要素が描画されてからでないと再生準備ができない
    if (loading || !video || video.status !== 'public' || !videoRef.current) return;

    // 💡 すでに HLS インスタンスが存在する場合は再初期化しない（再レンダリング対策）
    if (hlsRef.current) return;

    const videoEl = videoRef.current;
    const streamUrl = `/api/videos/${video.id}/stream/playlist.m3u8`;
    // 読み直しのときは前の再生位置から始める（一度だけ使う）
    const resume = resumeRef.current;
    resumeRef.current = null;

    // MSE が使えるブラウザでは HLS.js で再生する
    if (Hls.isSupported()) {
      const hls = new Hls({ debug: true, startPosition: resume ? resume.time : -1 });
      hlsRef.current = hls;
      setActiveQualityLabel('');

      // マニフェスト解析後、利用可能な画質の一覧を作る（先頭に「自動」を加える）
      hls.on(Hls.Events.MANIFEST_PARSED, (_event, data) => {
        const qualities = data.levels.map((level, index) => ({
          level: index,
          label: level.height ? `${level.height}p` : `${Math.round(level.bitrate / 1000)}kbps`,
        }));
        setAvailableQualities([{ level: -1, label: '自動' }, ...qualities]);
        setCurrentQuality('auto');
        if (resume?.play) {
          videoEl.play().catch(() => { /* 自動再生が止められたときは押してもらう */ });
        }
      });

      // 画質が切り替わったら、「自動」の横に出す実際の画質ラベルを更新する
      hls.on(Hls.Events.LEVEL_SWITCHED, (_event, data) => {
        const currentLevel = hls.levels[data.level];
        if (currentLevel) {
          const label = currentLevel.height ? `${currentLevel.height}p` : `${Math.round(currentLevel.bitrate / 1000)}kbps`;
          setActiveQualityLabel(`(${label})`);
        }
      });

      // 致命的エラー時の復旧: ネットワークエラーは読み込みを再開し、メディアエラーは復旧を試み、
      // それ以外はインスタンスを破棄する
      hls.on(Hls.Events.ERROR, (_event, data) => {
        if (data.fatal) {
          switch (data.type) {
            case Hls.ErrorTypes.NETWORK_ERROR: hls.startLoad(); break;
            case Hls.ErrorTypes.MEDIA_ERROR: hls.recoverMediaError(); break;
            default:
              hls.destroy();
              hlsRef.current = null;
              break;
          }
        }
      });

      hls.loadSource(streamUrl);
      hls.attachMedia(videoEl);

      // アンマウント時などに HLS インスタンスを破棄する
      return () => {
        if (hlsRef.current) {
          hlsRef.current.destroy();
          hlsRef.current = null;
        }
      };
    } else if (videoEl.canPlayType('application/vnd.apple.mpegurl')) {
      // Safari など HLS をネイティブ再生できるブラウザでは src に直接指定する（画質選択は出ない）
      videoEl.src = streamUrl;
      if (resume) {
        const onLoaded = () => {
          videoEl.currentTime = resume.time;
          if (resume.play) videoEl.play().catch(() => { /* 自動再生が止められたときは押してもらう */ });
        };
        videoEl.addEventListener('loadedmetadata', onLoaded, { once: true });
        return () => videoEl.removeEventListener('loadedmetadata', onLoaded);
      }
    } else {
      setError('お使いのブラウザはHLS動画の再生に対応していません。');
    }
    // ポーリングで video オブジェクトが更新されるたびに HLS を作り直さないよう、id / status のみを依存にする
    // （playerKey は高画質が足されたあとの読み直し用）
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, video?.id, video?.status, playerKey]);

  // --- [3] フルスクリーンハンドリング ---
  // Esc キーなどボタン以外で解除された場合も含め、フルスクリーン状態を document と同期する
  useEffect(() => {
    const handleFullscreenChange = () => {
      setIsFullscreen(!!fullscreenElement());
    };
    document.addEventListener('fullscreenchange', handleFullscreenChange);
    document.addEventListener('webkitfullscreenchange', handleFullscreenChange);
    return () => {
      document.removeEventListener('fullscreenchange', handleFullscreenChange);
      document.removeEventListener('webkitfullscreenchange', handleFullscreenChange);
    };
  }, []);

  // --- プレイヤー操作のハンドラ ---
  // 再生/一時停止を切り替える（video の onPlay / onPause でも状態は同期される）
  const togglePlayPause = () => {
    if (videoRef.current) {
      isPlaying ? videoRef.current.pause() : videoRef.current.play();
      setIsPlaying(!isPlaying);
    }
  };

  // シークバーの操作で再生位置を移動する
  const handleSeek = (_event: Event, newValue: number | number[]) => {
    if (videoRef.current) {
      videoRef.current.currentTime = newValue as number;
      setCurrentTime(newValue as number);
    }
  };

  // 音量スライダーの操作を反映する。0 にしたときはミュート扱いにする
  const handleVolumeChange = (_event: Event, newValue: number | number[]) => {
    if (videoRef.current) {
      const newVolume = newValue as number;
      videoRef.current.volume = newVolume;
      setVolume(newVolume);
      setIsMuted(newVolume === 0);
    }
  };

  // ミュートを切り替える。音量 0 のまま解除した場合は 0.5 に戻す。
  // 注: ここでは isMuted の state を更新していない
  const toggleMute = () => {
    if (videoRef.current) {
      const newMuted = !isMuted;
      videoRef.current.muted = newMuted;
      if (!newMuted && volume === 0) {
        setVolume(0.5);
        videoRef.current.volume = 0.5;
      }
    }
  };

  // コンテナ（動画とコントロールバー）をフルスクリーン表示にする／解除する。
  // 要素のフルスクリーンが使えない iPhone では、video 要素の標準フルスクリーン（OS のプレイヤー）を使う
  const toggleFullscreen = () => {
    const container = videoContainerRef.current as WebkitElement | null;
    if (!container) return;
    if (fullscreenElement()) {
      if (document.exitFullscreen) document.exitFullscreen();
      else (document as WebkitDocument).webkitExitFullscreen?.();
      return;
    }
    const doc = document as WebkitDocument;
    if ((document.fullscreenEnabled || doc.webkitFullscreenEnabled) && (container.requestFullscreen || container.webkitRequestFullscreen)) {
      if (container.requestFullscreen) container.requestFullscreen().catch(() => undefined);
      else container.webkitRequestFullscreen?.();
      return;
    }
    (videoRef.current as WebkitVideoElement | null)?.webkitEnterFullscreen?.();
  };

  // 画質を選択する。'auto' は HLS.js の自動切り替え（currentLevel = -1）に対応する
  const handleQualityChange = (event: SelectChangeEvent<number | 'auto'>) => {
    const selectedQuality = event.target.value as number | 'auto';
    setCurrentQuality(selectedQuality);
    if (hlsRef.current) {
      hlsRef.current.currentLevel = selectedQuality === 'auto' ? -1 : (selectedQuality as number);
    }
  };

  // 確認ダイアログの後に動画を削除し、トップページへ戻る。
  // /api/videos/delete/:id は nginx で video-upload-api の DELETE /api/videos/:id に書き換えられる
  const handleDelete = async () => {
    if (window.confirm('本当にこの動画を削除しますか？')) {
      try {
        await axios.delete(`/api/videos/delete/${id}`, { headers: { Authorization: `Bearer ${token}` } });
        alert('動画を削除しました。');
        navigate('/');
      } catch (err) {
        setError('動画の削除に失敗しました。');
      }
    }
  };

  // 読み込み中、またはスキャン・変換処理中（終端でない状態）は待機画面を表示する。
  // 進み具合（progress）があれば段階と % を、無ければ今までどおり status・processing_details を出す
  if (loading || (!error && video && !TERMINAL_STATUSES.includes(video.status))) {
    if (loading) {
      return <Container><ProcessingProgress fallback="動画を読み込み中..." hint="" /></Container>;
    }
    let message = '動画を準備中...';
    if (video?.status === 'scanning') {
      message = 'セキュリティスキャンを実行中...';
    } else if (video?.status === 'processing') {
      message = video?.processing_details || '動画ファイルを準備中...';
    }
    return (
        <Container>
          <ProcessingProgress
              progress={video?.progress}
              fallback={message}
              hint="ページを開いたままにすると、終わりしだい再生できるようになります。"
          />
        </Container>
    );
  }

  // エラー・未取得・処理失敗（public 以外の終端ステータス）の表示
  if (error) return <Container><Alert severity="error">{error}</Alert></Container>;
  if (!video) return <Container><Alert severity="warning">動画が見つかりません。</Alert></Container>;
  if (video.status !== 'public' && TERMINAL_STATUSES.includes(video.status)) {
    return <Container><Alert severity="error">動画の処理に失敗しました: {video.processing_details || video.status}</Alert></Container>;
  }

  // 投稿者本人または管理者なら編集・削除ボタンを出す（表示制御のみ。実際の権限判定はバックエンドで行う）
  const canEdit = user && (String(user.userID) === String(video.uploader_id) || user.isAdmin);
  // 共有リンクの設定は投稿者本人だけ
  const isOwner = Boolean(user && String(user.userID).toLowerCase() === String(video.uploader_id).toLowerCase());

  // 公開後に残りの画質を足している間の帯の文言（例: 公開済み（高画質を変換中 60%・あと約3分））
  let enhanceText = '';
  const enhancePct = progressPercent(video.progress);
  if (enhancing && video.progress) {
    const parts = [video.progress.label + (enhancePct != null ? ` ${enhancePct}%` : '')];
    const eta = formatEta(video.progress.eta_seconds);
    if (eta) parts.push(eta);
    enhanceText = `公開済み（${parts.join('・')}）`;
  }

  return (
      <Container>
        <Typography variant="h4" component="h1" gutterBottom sx={{ wordBreak: 'break-word' }}>{video.title}</Typography>

        {/* 公開後に残りの画質を足している間の帯。再生はこのままできる */}
        {enhancing && (
            <Alert severity="info" sx={{ mb: 2 }} role="status">
              <Typography variant="body2">{enhanceText}</Typography>
              <Typography variant="caption" color="text.secondary" display="block">
                今は軽い画質で再生できます。高い画質は変換が終わりしだい使えるようになります。
              </Typography>
              {enhancePct != null ? (
                  <LinearProgress variant="determinate" value={enhancePct} sx={{ mt: 1 }} />
              ) : (
                  <LinearProgress sx={{ mt: 1 }} />
              )}
            </Alert>
        )}

        {/* 再生中に高画質が足されたとき。押すと今の位置のまま読み直す */}
        {hqReady && (
            <Alert
                severity="success"
                sx={{ mb: 2 }}
                action={<Button color="inherit" size="small" onClick={reloadWithNewQualities}>読み直す</Button>}
                onClose={() => setHqReady(false)}
            >
              高画質が使えるようになりました
            </Alert>
        )}

        {/* 公開後に一部の画質を作れなかったとき（投稿者・管理者だけに控えめに出す） */}
        {canEdit && !enhancing && video.processing_details && (
            <Alert severity="warning" variant="outlined" sx={{ mb: 2, py: 0 }}>
              <Typography variant="caption">{video.processing_details}</Typography>
            </Alert>
        )}

        {/* プレイヤー本体（最大 800x450、16:9 のまま画面幅に合わせて縮む）。マウスが乗っている間だけコントロールバーを表示する */}
        <Box
            ref={videoContainerRef}
            sx={{ width: '100%', maxWidth: 800, aspectRatio: '16 / 9', mx: 'auto', mb: 3, backgroundColor: 'black', position: 'relative' }}
            onMouseEnter={() => setControlsVisible(true)}
            onMouseLeave={() => setControlsVisible(false)}
        >
          {/* playsInline: iPhone で再生と同時に勝手にフルスクリーンにならないようにする */}
          <video
              ref={videoRef}
              playsInline
              style={{ width: '100%', height: '100%', objectFit: 'contain', display: 'block' }}
              onClick={togglePlayPause}
              onPlay={() => { hasPlayedRef.current = true; setIsPlaying(true); }}
              onPause={() => setIsPlaying(false)}
              onTimeUpdate={(e) => setCurrentTime(e.currentTarget.currentTime)}
              onLoadedMetadata={(e) => setDuration(e.currentTarget.duration)}
          />
          <ControlBar sx={{ opacity: controlsVisible || isTouchDevice ? 1 : 0 }}>
            <IconButton onClick={togglePlayPause} sx={{ color: 'white' }}>
              {isPlaying ? <PauseIcon /> : <PlayArrowIcon />}
            </IconButton>
            <TimeText>{formatTime(currentTime)}</TimeText>
            <Slider
                value={currentTime}
                max={duration || 0}
                onChange={handleSeek}
                sx={{ color: 'white', mx: { xs: 1, sm: 2 }, minWidth: 0 }}
            />
            {/* スマホでは幅が足りないため総時間と音量スライダーを省く（音量は端末のボタンで変えられる） */}
            <TimeText sx={{ display: { xs: 'none', sm: 'block' } }}>{formatTime(duration)}</TimeText>
            <IconButton onClick={toggleMute} sx={{ color: 'white' }}>
              {isMuted || volume === 0 ? <VolumeOffIcon /> : <VolumeUpIcon />}
            </IconButton>
            <Slider
                value={volume}
                max={1}
                step={0.1}
                onChange={handleVolumeChange}
                sx={{ width: 100, color: 'white', mx: 1, display: { xs: 'none', sm: 'inline-block' } }}
            />
            {/* 画質選択（「自動」以外の画質がある場合のみ）。メニューはフルスクリーン中も見えるようコンテナ内に描画する */}
            {availableQualities.length > 1 && (
                <FormControl variant="standard" size="small" sx={{ minWidth: { xs: 64, sm: 120 }, ml: 1 }}>
                  <Select
                      value={currentQuality}
                      onChange={handleQualityChange}
                      sx={{ color: 'white', '& .MuiSvgIcon-root': { color: 'white' }, '&:before': { borderColor: 'white' }, '&:hover:not(.Mui-disabled):before': { borderColor: 'white' } }}
                      renderValue={(value) => (
                          <Typography noWrap sx={{ color: 'white', fontSize: { xs: '0.75rem', sm: '1rem' } }}>
                            {value === 'auto' ? `自動 ${activeQualityLabel}` : availableQualities.find(q => q.level === value)?.label || ''}
                          </Typography>
                      )}
                      MenuProps={{
                        container: videoContainerRef.current,
                      }}
                  >
                    {availableQualities.map((q) => (
                        <MenuItem key={q.level} value={q.level === -1 ? 'auto' : q.level}>
                          {q.level === -1 ? `自動 ${activeQualityLabel}` : q.label}
                        </MenuItem>
                    ))}
                  </Select>
                </FormControl>
            )}
            <IconButton onClick={toggleFullscreen} sx={{ color: 'white' }}>
              {isFullscreen ? <FullscreenExitIcon /> : <FullscreenIcon />}
            </IconButton>
          </ControlBar>
        </Box>

        {/* 投稿者・投稿日と、編集・削除ボタン */}
        <Box sx={{ display: 'flex', flexWrap: 'wrap', justifyContent: 'space-between', alignItems: 'center', gap: 1, mt: 2 }}>
          <Typography variant="subtitle1" color="text.secondary" sx={{ wordBreak: 'break-word' }}>

            投稿者: {uploader?.username || 'Unknown User'}<AdminBadge userId={video.uploader_id} /> | 投稿日: {new Date(video.created_at).toLocaleDateString()}
          </Typography>
          {canEdit && (
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
                <Tooltip title="動画詳細を編集">
                  <IconButton component={RouterLink} to={`/edit-video/${video.id}`}><EditIcon /></IconButton>
                </Tooltip>
                <Button variant="contained" color="error" onClick={handleDelete}>削除</Button>
              </Box>
          )}
        </Box>
        <Typography variant="body1" sx={{ mt: 2, whiteSpace: 'pre-wrap' }}>
          {video.description}
        </Typography>
        {isOwner && (
            <ShareLinkPanel
                key={video.id}
                kind="videos"
                id={video.id}
                initial={{ is_private: Boolean(video.is_private), share_token: video.share_token }}
            />
        )}
      </Container>
  );
};

export default VideoDetailPage;