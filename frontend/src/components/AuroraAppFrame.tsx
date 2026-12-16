import { useEffect, useRef, useState } from 'react';
import { Alert, Box, Button, IconButton, Paper, Tooltip } from '@mui/material';
import FullscreenIcon from '@mui/icons-material/Fullscreen';
import FullscreenExitIcon from '@mui/icons-material/FullscreenExit';
import { AuroraApp, isSafeAppUrl } from '../api/aurora';
import { appFrameAllowed, isFramed } from '../api/auroraAppPage';

/**
 * iframe の sandbox（Docs/AuroraLink.md 4.13.10）。
 * - allow-scripts・allow-same-origin：ゲームが自分のファイルを fetch で読み（Unity の .data・.wasm）、セーブに localStorage・IndexedDB を
 *   使えるように。allow-same-origin が無いと中身は不透明なオリジンになり、CSP の 'self' と CORS で自分のファイルも読めない。
 *   「scripts と same-origin を一緒に付けると sandbox を外せる」のは、中身が埋め込む側と同じオリジンのときだけ。ここでは中身はいつも
 *   この鯖の画面とは別のサイト（AURORA_APPS_ORIGIN。isSafeAppUrl で確かめる）なので、中身は自分のオリジンのものしか触れない。
 * - allow-forms・allow-pointer-lock・allow-orientation-lock：ゲームの入力・マウスの固定・画面の向き。
 * - 付けないもの：allow-top-navigation*（この画面を偽のページに替えさせない）、allow-popups*（外へのウィンドウを開かせない）、
 *   allow-modals（alert・confirm・prompt で偽のダイアログを出させない）、allow-downloads、allow-presentation、
 *   allow-storage-access-by-user-activation。
 */
export const APP_SANDBOX = 'allow-scripts allow-same-origin allow-forms allow-pointer-lock allow-orientation-lock';
/** iframe に渡す機能（camera・microphone などは渡さない。アプリのホストの Permissions-Policy でも断る）。 */
export const APP_ALLOW = 'fullscreen; autoplay; gamepad';

// ゲームの枠の大きさ（GameDetailPage と同じ）と、元の大きさが分からないときの大きさ
const FRAME_W = 800;
const FRAME_H = 450;
const DEFAULT_W = 960;
const DEFAULT_H = 600;

/**
 * ほかの鯖のゲーム・静的サイトの枠。中身はこの鯖の画面とは別のサイトの URL（app.url）からだけ読み、
 * isSafeAppUrl が通らなければ何も出さない。この画面は message のイベントを聞かず、postMessage もしない
 * （枠の中身から何も受け取らない）。
 * ゲームは GameDetailPage と同じ 800×450 の枠に元の大きさで描き、scale・offset_x・offset_y で動かす（「全画面」は
 * この鯖の枠を全画面にする）。静的サイトは幅いっぱい・高さ 70vh。
 */
const AuroraAppFrame = ({ app }: { app: AuroraApp }) => {
  const boxRef = useRef<HTMLDivElement>(null);
  const [isFullscreen, setIsFullscreen] = useState(false);
  const [windowSize, setWindowSize] = useState({ width: window.innerWidth, height: window.innerHeight });

  useEffect(() => {
    const onChange = () => {
      setIsFullscreen(!!document.fullscreenElement && document.fullscreenElement === boxRef.current);
      setWindowSize({ width: window.innerWidth, height: window.innerHeight });
    };
    document.addEventListener('fullscreenchange', onChange);
    window.addEventListener('resize', onChange);
    return () => {
      document.removeEventListener('fullscreenchange', onChange);
      window.removeEventListener('resize', onChange);
    };
  }, []);

  const toggleFullscreen = () => {
    const el = boxRef.current;
    if (!el) return;
    if (!document.fullscreenElement) {
      el.requestFullscreen?.().catch(() => undefined);
    } else {
      document.exitFullscreen?.().catch(() => undefined);
    }
  };

  // URL を出す直前にもう一度確かめる（通らなければ枠を出さない）
  if (!isSafeAppUrl(app.url, app.kind, app.node_id, app.id)) return null;
  // この画面が枠の中（ほかのアプリが自分の枠をこの鯖の画面に移したものなど）なら出さない
  if (isFramed()) {
    return (
      <Alert severity="error" sx={{ mb: 2 }}>
        この画面は枠の中では開けません。
      </Alert>
    );
  }
  // この文書をそのページの URL で読んだとき（nginx がそのアプリのオリジンだけを frame-src にした CSP）だけ枠を出す。
  // SPA の中で移ってきたときは AuroraAppDocumentGuard が読み直す（それまでは出さない）
  if (!appFrameAllowed(app.kind, app.node_id, app.id)) {
    return (
      <Alert
        severity="info"
        sx={{ mb: 2 }}
        action={
          <Button color="inherit" size="small" onClick={() => window.location.reload()}>
            読み直す
          </Button>
        }
      >
        安全のため、このページを読み直してから表示します。
      </Alert>
    );
  }

  const iframe = (
    <iframe
      key={app.url}
      src={app.url}
      title={app.title}
      sandbox={APP_SANDBOX}
      allow={APP_ALLOW}
      allowFullScreen
      referrerPolicy="no-referrer"
      style={{ width: '100%', height: '100%', border: 0, display: 'block', backgroundColor: app.kind === 'site' ? '#fff' : '#000' }}
    />
  );

  const fullscreenButton = (
    <Tooltip title={isFullscreen ? '全画面を終える' : '全画面'}>
      <IconButton
        onClick={toggleFullscreen}
        aria-label={isFullscreen ? '全画面を終える' : '全画面'}
        sx={{
          position: 'absolute',
          right: 8,
          bottom: 8,
          zIndex: 1,
          bgcolor: 'rgba(0, 0, 0, 0.5)',
          color: 'white',
          '&:hover': { bgcolor: 'rgba(0, 0, 0, 0.7)' },
        }}
      >
        {isFullscreen ? <FullscreenExitIcon /> : <FullscreenIcon />}
      </IconButton>
    </Tooltip>
  );

  if (app.kind === 'site') {
    return (
      <Paper
        ref={boxRef}
        elevation={3}
        sx={{
          width: '100%',
          height: '70vh',
          mb: 2,
          overflow: 'hidden',
          position: 'relative',
          '&:fullscreen': { width: '100%', height: '100%' },
        }}
      >
        {iframe}
        {fullscreenButton}
      </Paper>
    );
  }

  // ゲーム：元の大きさで描き、CSS の transform で動かす・拡げる
  const nativeWidth = app.width || DEFAULT_W;
  const nativeHeight = app.height || DEFAULT_H;
  let transform: string;
  if (isFullscreen) {
    // 全画面：画面に収まる最大の倍率で真ん中に（保存された調整は使わない）
    const scale = Math.min(windowSize.width / nativeWidth, windowSize.height / nativeHeight);
    transform = `scale(${scale})`;
  } else {
    const base = Math.min(FRAME_W / nativeWidth, FRAME_H / nativeHeight);
    transform = `translate(${app.offset_x}px, ${app.offset_y}px) scale(${base * app.scale})`;
  }

  return (
    <Paper
      ref={boxRef}
      elevation={3}
      sx={{
        width: `${FRAME_W}px`,
        height: `${FRAME_H}px`,
        maxWidth: '100%',
        mx: 'auto',
        mb: 2,
        overflow: 'hidden',
        position: 'relative',
        backgroundColor: '#000',
        display: 'flex',
        justifyContent: 'center',
        alignItems: 'center',
        '&:fullscreen': { width: '100%', height: '100%', maxWidth: '100%' },
      }}
    >
      <Box
        sx={{
          width: `${nativeWidth}px`,
          height: `${nativeHeight}px`,
          transform,
          transformOrigin: 'center center',
          flexShrink: 0,
          transition: 'transform 0.3s ease-out',
        }}
      >
        {iframe}
      </Box>
      {fullscreenButton}
    </Paper>
  );
};

export default AuroraAppFrame;
