import { useEffect, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import { Box, Card, CardContent, CardMedia, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import { AuroraMusic, auroraApi, auroraMusicPagePath, formatDate } from '../api/aurora';
import AuroraKindBadge from './AuroraKindBadge';

/**
 * ほかの鯖の曲のジャケット画像を読む（相手の画像は /api/aurora/... からだけ、ログインの情報を送らない口で読み、Blob の URL で出す）。
 * enabled が false のあいだは読まない（カードが画面に近づくまで待つため）。読めなければ null。
 */
export const useAuroraMusicCover = (music: AuroraMusic | null, enabled = true): string | null => {
  const [src, setSrc] = useState<string | null>(null);
  const node = music?.node_id ?? '';
  const id = music?.id ?? '';
  const wanted = !!music?.has_cover && enabled;
  useEffect(() => {
    if (!wanted) return;
    const ctrl = new AbortController();
    let objectUrl: string | null = null;
    auroraApi
      .musicCover(node, id, ctrl.signal)
      .then((blob) => {
        if (ctrl.signal.aborted) return;
        objectUrl = URL.createObjectURL(blob);
        setSrc(objectUrl);
      })
      .catch(() => undefined);
    return () => {
      ctrl.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
      setSrc(null);
    };
  }, [wanted, node, id]);
  return src;
};

/** ジャケット画像。無い・読めないときは音符のアイコンを出す。画面に近づいてから読む（AuroraVideoCard と同じ）。 */
const Cover = ({ music }: { music: AuroraMusic }) => {
  const boxRef = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(false);
  const [failed, setFailed] = useState(false);
  const src = useAuroraMusicCover(music, visible);

  useEffect(() => {
    if (!music.has_cover || visible) return;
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
  }, [music.has_cover, visible]);

  useEffect(() => {
    setFailed(false);
  }, [src]);

  if (!src || failed) {
    return (
      <Box
        ref={boxRef}
        sx={{ aspectRatio: '16 / 9', bgcolor: 'grey.900', display: 'flex', alignItems: 'center', justifyContent: 'center' }}
      >
        <MusicNoteIcon sx={{ fontSize: 48, color: 'grey.600' }} />
      </Box>
    );
  }
  // この鯖の音楽のカード（HomePage）と同じく、ジャケットは切らずに収める
  return (
    <CardMedia
      component="img"
      image={src}
      alt=""
      onError={() => setFailed(true)}
      sx={{ aspectRatio: '16 / 9', objectFit: 'contain', bgcolor: 'black' }}
    />
  );
};

/**
 * Aurora-Link でつながっている鯖の曲 1 件のカード（/aurora の一覧とトップページで使う）。
 * この鯖の音楽のカードと同じく曲名の下にアーティスト名を出し、鯖の名前と右上の印（音楽と「ほかの鯖」）で見分けられるようにする。
 * 開くのはこの鯖の /aurora/<node>/music/<id>。peerName は表示する鯖の名前（呼ぶ側が peerDisplayNames で作る）。
 */
const AuroraMusicCard = ({ music, peerName }: { music: AuroraMusic; peerName: string }) => (
  <Card
    component={RouterLink}
    to={auroraMusicPagePath(music.node_id, music.id) ?? '/aurora'}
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
    <Cover music={music} />
    <CardContent sx={{ flexGrow: 1 }}>
      <Typography gutterBottom variant="h6" component="div" noWrap title={music.title}>
        {music.title}
      </Typography>
      {music.artist && (
        <Typography variant="body2" color="text.secondary" noWrap title={music.artist}>
          {music.artist}
        </Typography>
      )}
      <Stack direction="row" alignItems="center" spacing={0.5} sx={{ minWidth: 0 }}>
        <HubIcon sx={{ fontSize: 16, color: 'text.secondary' }} />
        <Typography variant="body2" color="text.secondary" noWrap>
          {peerName}
        </Typography>
      </Stack>
      {formatDate(music.created_at) && (
        <Typography variant="caption" color="text.secondary">
          {formatDate(music.created_at)}
        </Typography>
      )}
    </CardContent>
    <AuroraKindBadge kind="music" />
  </Card>
);

export default AuroraMusicCard;
