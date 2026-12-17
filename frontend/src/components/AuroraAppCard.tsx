import { ComponentProps, ReactNode, useEffect, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import { Box, Card, CardContent, CardMedia, Chip, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import WebIcon from '@mui/icons-material/Web';
import { AuroraApp, appKindPath, auroraApi, formatDate } from '../api/aurora';

/** 種類ごとの表示（チップの文字とアイコン）。 */
export const APP_KIND_LABEL = { game: 'ゲーム', site: '静的サイト' } as const;

export const AppKindIcon = ({ kind, ...props }: { kind: AuroraApp['kind'] } & ComponentProps<typeof WebIcon>) =>
  kind === 'game' ? <SportsEsportsIcon {...props} /> : <WebIcon {...props} />;

/**
 * サムネイル。無い・読めないときは種類のアイコンを出す（相手の鯖の画像は /api/aurora/... からだけ読む）。
 * <img src> で読むと Cookie が付くので、ログインの情報を送らない口で画像を読み、Blob の URL で出す（AuroraVideoCard と同じ）。
 * 画面に近づいてから読む。
 */
const Thumb = ({ app, fallback }: { app: AuroraApp; fallback: ReactNode }) => {
  const boxRef = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(false);
  const [src, setSrc] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const wanted = app.has_thumbnail;

  useEffect(() => {
    if (!wanted || visible) return;
    const el = boxRef.current;
    if (!el || typeof IntersectionObserver === 'undefined') {
      setVisible(true);
      return;
    }
    const io = new IntersectionObserver(
      (entries) => {
        if (entries.some((e) => e.isIntersecting)) {
          setVisible(true);
          io.disconnect();
        }
      },
      { rootMargin: '200px' },
    );
    io.observe(el);
    return () => io.disconnect();
  }, [wanted, visible]);

  useEffect(() => {
    if (!wanted || !visible) return;
    const ctrl = new AbortController();
    let objectUrl: string | null = null;
    setFailed(false);
    auroraApi
      .appThumbnail(app.kind, app.node_id, app.id, ctrl.signal)
      .then((blob) => {
        if (ctrl.signal.aborted) return;
        objectUrl = URL.createObjectURL(blob);
        setSrc(objectUrl);
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setFailed(true);
      });
    return () => {
      ctrl.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
      setSrc(null);
    };
  }, [wanted, visible, app.kind, app.node_id, app.id]);

  if (!wanted || failed || !src) {
    return (
      <Box
        ref={boxRef}
        sx={{ aspectRatio: '16 / 9', bgcolor: 'grey.900', display: 'flex', alignItems: 'center', justifyContent: 'center' }}
      >
        {fallback}
      </Box>
    );
  }
  return (
    <CardMedia
      component="img"
      image={src}
      alt=""
      onError={() => setFailed(true)}
      sx={{ aspectRatio: '16 / 9', objectFit: 'cover', bgcolor: 'black' }}
    />
  );
};

/**
 * Aurora-Link でつながっている鯖のゲーム・静的サイト 1 件のカード（/aurora の一覧とトップページで使う）。
 * 「ほかの鯖」の印・種類・鯖の名前を出し、この鯖の投稿と見分けられるようにする。開くのはこの鯖の
 * /aurora/<node>/games/<id>・/aurora/<node>/sites/<id>（そこで注意書きと一緒に別のサイトの枠で動かす）。
 * peerName は表示する鯖の名前（呼ぶ側が peerDisplayNames で作る）。
 */
const AuroraAppCard = ({ app, peerName }: { app: AuroraApp; peerName: string }) => (
  <Card
    component={RouterLink}
    to={`/aurora/${app.node_id}/${appKindPath(app.kind)}/${app.id}`}
    sx={{
      height: '100%',
      display: 'flex',
      flexDirection: 'column',
      textDecoration: 'none',
      boxShadow: 1,
      position: 'relative',
      '&:hover': { transform: 'translateY(-4px)', boxShadow: 6 },
      transition: 'transform 0.2s ease-in-out, box-shadow 0.2s ease-in-out',
    }}
  >
    <Thumb app={app} fallback={<AppKindIcon kind={app.kind} sx={{ fontSize: 48, color: 'grey.600' }} />} />
    <CardContent sx={{ flexGrow: 1 }}>
      <Typography gutterBottom variant="h6" component="div" noWrap title={app.title}>
        {app.title}
      </Typography>
      <Stack direction="row" spacing={0.5} useFlexGap flexWrap="wrap" sx={{ mb: 0.5 }}>
        <Chip size="small" icon={<AppKindIcon kind={app.kind} />} label={APP_KIND_LABEL[app.kind]} />
        <Chip size="small" color="secondary" variant="outlined" icon={<HubIcon />} label="ほかの鯖" />
      </Stack>
      <Stack direction="row" alignItems="center" spacing={0.5} sx={{ minWidth: 0 }}>
        <HubIcon sx={{ fontSize: 16, color: 'text.secondary' }} />
        <Typography variant="body2" color="text.secondary" noWrap>
          {peerName}
        </Typography>
      </Stack>
      {formatDate(app.created_at) && (
        <Typography variant="caption" color="text.secondary">
          {formatDate(app.created_at)}
        </Typography>
      )}
    </CardContent>
    {/* 右上に「ほかの鯖」の印を出す（トップページでこの鯖の投稿と見分けられるように） */}
    <Box
      sx={{
        position: 'absolute',
        top: 8,
        right: 8,
        backgroundColor: 'rgba(100, 100, 100, 0.7)',
        borderRadius: 1,
        p: '2px 4px',
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
      }}
      title={`Aurora-Link でつながっている鯖の${APP_KIND_LABEL[app.kind]}`}
    >
      <HubIcon sx={{ fontSize: 18, color: 'white' }} />
    </Box>
  </Card>
);

export default AuroraAppCard;
