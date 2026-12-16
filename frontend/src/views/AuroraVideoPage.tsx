import { useEffect, useRef, useState } from 'react';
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
  InputLabel,
  MenuItem,
  Select,
  SelectChangeEvent,
  Stack,
  Typography,
} from '@mui/material';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import HubIcon from '@mui/icons-material/Hub';
import Hls, { FetchLoader } from 'hls.js';
import {
  AuroraVideo,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraErrorText,
  auroraHlsFetchSetup,
  auroraPlaylistUrl,
  formatDate,
  formatNodeId,
  isAllowedHlsUrl,
  isCoreMissing,
  isNodeId,
  isVideoId,
} from '../api/aurora';

// hls.js の FetchLoader が使えるか（fetch・ReadableStream・AbortController）
const canFetch = (): boolean =>
  typeof self.fetch === 'function' &&
  typeof self.AbortController === 'function' &&
  typeof self.ReadableStream === 'function' &&
  typeof self.Request === 'function';

// 再生の誤りを文にする（HTTP のステータスが分かるときはそれに合わせる）
const playErrorText = (code: number): string => {
  switch (code) {
    case 403:
      return 'この動画は今は見られません（相手の鯖が見せていません）。';
    case 404:
      return '動画のデータが見つかりませんでした。';
    case 429:
      return 'アクセスが集中しています。少し待ってからお試しください。';
    case 502:
    case 504:
      return '相手の鯖に届かないか、相手の鯖のデータが正しくありませんでした。';
    case 503:
      return 'いまは再生できません（この鯖が孤立中など）。';
    default:
      return '再生できませんでした。相手の鯖に届かないか、動画のデータが正しくありません。';
  }
};

/**
 * Aurora-Link の動画の再生ページ（/aurora/:node/videos/:id）。
 * 相手の鯖の動画を、この鯖の /api/aurora/... を通して hls.js で再生する。
 * 題・説明は相手の鯖が書いたものなので、文字としてだけ表示する（リンクにしない）。
 */
const AuroraVideoPage = () => {
  const { node = '', id = '' } = useParams<{ node: string; id: string }>();
  // URL の ID の形が違えば API を呼ばずに「見つかりません」
  const valid = isNodeId(node) && isVideoId(id);

  const [video, setVideo] = useState<AuroraVideo | null>(null);
  const [loading, setLoading] = useState(valid);
  const [error, setError] = useState('');
  const [playError, setPlayError] = useState('');
  const videoRef = useRef<HTMLVideoElement>(null);
  const hlsRef = useRef<Hls | null>(null);
  // HLS の画質（-1 は自動）
  const [qualities, setQualities] = useState<{ level: number; label: string }[]>([]);
  const [quality, setQuality] = useState(-1);

  // 動画の情報
  useEffect(() => {
    if (!valid) return;
    const ctrl = new AbortController();
    setLoading(true);
    setError('');
    setVideo(null);
    auroraApi
      .video(node, id, ctrl.signal)
      .then((v) => setVideo(v))
      .catch((err) => {
        if (axios.isCancel(err)) return;
        setError(
          isCoreMissing(err)
            ? NOT_IN_USE_TEXT
            : auroraErrorText(err, '動画を読み込めませんでした。', {
                403: 'この動画は今は見られません。',
                404: '動画が見つからないか、見せてもらえません。',
              }),
        );
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoading(false);
      });
    return () => ctrl.abort();
  }, [node, id, valid]);

  // hls.js の用意（動画の情報が読めて、読み込み中の表示が消えて video 要素が描かれてから）
  useEffect(() => {
    const el = videoRef.current;
    if (loading || !video || !el) return;
    const src = auroraPlaylistUrl(video.node_id, video.id);
    if (!src) return;
    setPlayError('');
    setQualities([]);
    setQuality(-1);

    if (Hls.isSupported()) {
      const vNode = video.node_id;
      const vId = video.id;
      const hls = new Hls({
        debug: false,
        // この鯖の HLS に無い機能は切っておく（相手の鯖が書いた再生リストで、別の URL・別の再生器を開かせない）
        enableInterstitialPlayback: false,
        enableDateRangeMetadataCues: false,
        enableEmsgMetadataCues: false,
        enableID3MetadataCues: false,
        enableWebVTT: false,
        enableIMSC1: false,
        // 読み込みは fetch で、ログインの情報（Authorization ヘッダー・Cookie）を付けずに、同じオリジンにだけ行う。
        // 再生リストに書かれた URL のうち、この動画の HLS の決まった形だけを読む（ほかは読まずに誤りにする）
        ...(canFetch() ? { loader: FetchLoader, fetchSetup: auroraHlsFetchSetup(vNode, vId) } : {}),
        // fetch が使えない古いブラウザーだけ XHR（同じオリジンなので Cookie は送られるが、Authorization ヘッダーは付けない）
        xhrSetup: (xhr, url) => {
          if (!isAllowedHlsUrl(url, vNode, vId)) throw new Error('blocked url');
          xhr.withCredentials = false;
        },
      });
      hlsRef.current = hls;
      let networkRetries = 0;
      let mediaRecovered = false;

      hls.on(Hls.Events.MANIFEST_PARSED, (_e, data) => {
        const qs = data.levels.map((level, index) => ({
          level: index,
          label: level.height ? `${level.height}p` : `${Math.round(level.bitrate / 1000)}kbps`,
        }));
        setQualities(qs);
      });

      // 致命的な誤り：通信は 3 回まで読み直し、メディアの誤りは 1 回だけ立て直す。だめなら止めて知らせる
      hls.on(Hls.Events.ERROR, (_e, data) => {
        if (!data.fatal) return;
        const manifest = data.details === Hls.ErrorDetails.MANIFEST_LOAD_ERROR || data.details === Hls.ErrorDetails.MANIFEST_PARSING_ERROR;
        if (data.type === Hls.ErrorTypes.NETWORK_ERROR && !manifest && networkRetries < 3) {
          networkRetries++;
          hls.startLoad();
          return;
        }
        if (data.type === Hls.ErrorTypes.MEDIA_ERROR && !mediaRecovered) {
          mediaRecovered = true;
          hls.recoverMediaError();
          return;
        }
        const code = typeof data.response?.code === 'number' ? data.response.code : 0;
        setPlayError(playErrorText(code));
        hls.destroy();
        if (hlsRef.current === hls) hlsRef.current = null;
      });

      hls.loadSource(src);
      hls.attachMedia(el);
      return () => {
        hls.destroy();
        if (hlsRef.current === hls) hlsRef.current = null;
      };
    }
    if (el.canPlayType('application/vnd.apple.mpegurl')) {
      // Safari など HLS をそのまま再生できるブラウザ（画質の選択は出ない）。
      // ブラウザーが自分で読むので、同じオリジンの Cookie は送られる（Authorization ヘッダーは付かない）
      el.src = src;
      return () => {
        el.removeAttribute('src');
        el.load();
      };
    }
    setPlayError('お使いのブラウザは HLS 動画の再生に対応していません。');
    // 動画が変わったときだけ作り直す
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, video?.node_id, video?.id]);

  const handleQuality = (e: SelectChangeEvent<number>) => {
    const level = Number(e.target.value);
    setQuality(level);
    if (hlsRef.current) hlsRef.current.currentLevel = level;
  };

  const backTo = isNodeId(node) ? `/aurora?node=${node}` : '/aurora';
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
  if (error || !video) {
    return (
      <Container>
        {backButton}
        <Alert severity="error">{error || '見つかりません。'}</Alert>
      </Container>
    );
  }

  const serverName = video.node_name || formatNodeId(video.node_id);

  return (
    <Container>
      {backButton}
      <Typography variant="h4" component="h1" gutterBottom sx={{ wordBreak: 'break-word' }}>
        {video.title}
      </Typography>

      <Box sx={{ width: '800px', maxWidth: '100%', aspectRatio: '16 / 9', mx: 'auto', mb: 2, bgcolor: 'black' }}>
        <video ref={videoRef} controls playsInline style={{ width: '100%', height: '100%', objectFit: 'contain' }} />
      </Box>
      {playError && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {playError}
        </Alert>
      )}

      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} alignItems={{ sm: 'center' }} justifyContent="space-between">
        <Stack direction="row" spacing={2} alignItems="center" sx={{ minWidth: 0 }}>
          <Chip icon={<HubIcon />} label={`${serverName} の動画`} title={formatNodeId(video.node_id)} />
          {formatDate(video.created_at) && (
            <Typography variant="subtitle1" color="text.secondary">
              投稿日: {formatDate(video.created_at)}
            </Typography>
          )}
        </Stack>
        {qualities.length > 1 && (
          <FormControl size="small" sx={{ minWidth: 120 }}>
            <InputLabel id="aurora-quality-label">画質</InputLabel>
            <Select<number> labelId="aurora-quality-label" label="画質" value={quality} onChange={handleQuality}>
              <MenuItem value={-1}>自動</MenuItem>
              {qualities.map((q) => (
                <MenuItem key={q.level} value={q.level}>
                  {q.label}
                </MenuItem>
              ))}
            </Select>
          </FormControl>
        )}
      </Stack>

      <Typography variant="body1" sx={{ mt: 2, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
        {video.description}
      </Typography>
      <Typography variant="caption" color="text.secondary" component="p" sx={{ mt: 3 }}>
        この動画は Aurora-Link でつながっている別の鯖（{serverName}）のものです。内容はその鯖が管理しています。
      </Typography>
    </Container>
  );
};

export default AuroraVideoPage;
