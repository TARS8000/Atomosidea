import { useEffect, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import { Box, Card, CardContent, CardMedia, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import VideocamIcon from '@mui/icons-material/Videocam';
import { AuroraVideo, auroraApi, auroraThumbnailUrl, formatDate } from '../api/aurora';

/**
 * サムネイル。無い・読めないときは動画のアイコンを出す（相手の鯖の画像は /api/aurora/... からだけ読む）。
 * <img src> で読むと Cookie が付くので、ログインの情報を送らない口で画像を読み、Blob の URL で出す。
 * 画面に近づいてから読む（一覧が長くても、見えていないカードの画像はまとめて読まない）。
 */
const Thumb = ({ video }: { video: AuroraVideo }) => {
  const boxRef = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(false);
  const [src, setSrc] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const wanted = video.has_thumbnail && !!auroraThumbnailUrl(video.node_id, video.id);

  // 画面に近づいたら読む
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
      .thumbnail(video.node_id, video.id, ctrl.signal)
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
  }, [wanted, visible, video.node_id, video.id]);

  if (!wanted || failed || !src) {
    return (
      <Box
        ref={boxRef}
        sx={{ aspectRatio: '16 / 9', bgcolor: 'grey.900', display: 'flex', alignItems: 'center', justifyContent: 'center' }}
      >
        <VideocamIcon sx={{ fontSize: 48, color: 'grey.600' }} />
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
 * Aurora-Link でつながっている鯖の動画 1 件のカード（/aurora の一覧とトップページで使う）。
 * peerName は表示する鯖の名前（同じ名前の鯖があればノード ID の頭を添えたもの。呼ぶ側が peerDisplayNames で作る）。
 */
const AuroraVideoCard = ({ video, peerName }: { video: AuroraVideo; peerName: string }) => (
  <Card
    component={RouterLink}
    to={`/aurora/${video.node_id}/videos/${video.id}`}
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
    <Thumb video={video} />
    <CardContent sx={{ flexGrow: 1 }}>
      <Typography gutterBottom variant="h6" component="div" noWrap title={video.title}>
        {video.title}
      </Typography>
      <Stack direction="row" alignItems="center" spacing={0.5} sx={{ minWidth: 0 }}>
        <HubIcon sx={{ fontSize: 16, color: 'text.secondary' }} />
        <Typography variant="body2" color="text.secondary" noWrap>
          {peerName}
        </Typography>
      </Stack>
      {formatDate(video.created_at) && (
        <Typography variant="caption" color="text.secondary">
          {formatDate(video.created_at)}
        </Typography>
      )}
    </CardContent>
    {/* 右上に「ほかの鯖の動画」の印を出す（トップページでこの鯖の投稿と見分けられるように） */}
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
      title="Aurora-Link でつながっている鯖の動画"
    >
      <HubIcon sx={{ fontSize: 18, color: 'white' }} />
    </Box>
  </Card>
);

export default AuroraVideoCard;
