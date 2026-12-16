import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import axios from 'axios';
import { Box, Button, CircularProgress, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import {
  AuroraPeerSummary,
  AuroraPublicStatus,
  AuroraVideo,
  MAX_QUERY_LEN,
  auroraApi,
  peerDisplayNames,
  shortNodeId,
} from '../api/aurora';
import AuroraVideoCard from './AuroraVideoCard';

// トップページに出す件数（続きは /aurora で見る）
const HOME_LIMIT = 8;

// カードの並べ方：1 枚 240px 以上を保ちながら、入るだけ列を増やす（スマホ 1 列〜PC 4 列）
const GRID_SX = {
  display: 'grid',
  gridTemplateColumns: 'repeat(auto-fill, minmax(min(100%, 240px), 1fr))',
  gap: 3,
} as const;

/**
 * トップページの「Aurora-Link でつながっている鯖の動画」。
 * Aurora-Link が無い・止まっている・孤立中・つながっている鯖が無いときは何も出さない（トップページを邪魔しない）。
 * query はトップページの検索語（確定したもの）。同じ語でほかの鯖の動画も探す。
 */
const AuroraHomeSection = ({ query }: { query: string }) => {
  const [status, setStatus] = useState<AuroraPublicStatus | null>(null);
  const [peers, setPeers] = useState<AuroraPeerSummary[]>([]);
  const [videos, setVideos] = useState<AuroraVideo[]>([]);
  const [loading, setLoading] = useState(false);
  const [failed, setFailed] = useState(false);
  const [partial, setPartial] = useState(false);

  // 状態と鯖の名前（最初に 1 回）。読めなければ何も出さない
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const st = await auroraApi.status();
        if (cancelled) return;
        setStatus(st);
        if (st.available && st.enabled && !st.isolated && st.peers_online > 0) {
          const ps = await auroraApi.peers().catch(() => [] as AuroraPeerSummary[]);
          if (!cancelled) setPeers(ps);
        }
      } catch (err) {
        if (!cancelled) setStatus(null);
        console.warn('[Aurora] Failed to load status for the home page:', err);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const usable = !!status && status.available && status.enabled && !status.isolated && status.peers_online > 0;
  const q = query.trim().slice(0, MAX_QUERY_LEN);

  // 動画（検索語が変わるたびに取り直す。前の読み込みは取り消す）
  useEffect(() => {
    if (!usable) return;
    const ctrl = new AbortController();
    setLoading(true);
    setFailed(false);
    auroraApi
      .videos(q, ctrl.signal)
      .then((res) => {
        const sorted = [...res.videos].sort((a, b) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0));
        setVideos(sorted);
        setPartial(res.errors.length > 0);
      })
      .catch((err) => {
        if (axios.isCancel(err)) return;
        // 混んでいる（503）などで読めないときは、トップページでは小さく知らせるだけにする
        setVideos([]);
        setPartial(false);
        setFailed(true);
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoading(false);
      });
    return () => ctrl.abort();
  }, [usable, q]);

  // 表示名（ほかの鯖・この鯖と同じ名前なら、ノード ID の頭を添える）
  const displayNames = useMemo(() => peerDisplayNames(peers, status?.name ? [status.name] : []), [peers, status?.name]);
  const peerName = useCallback(
    (v: AuroraVideo) => displayNames.get(v.node_id) || v.node_name || `${shortNodeId(v.node_id)}…`,
    [displayNames],
  );

  if (!usable) return null;
  // 検索していないのに 1 本も無いときは場所を取らない
  if (!loading && !failed && videos.length === 0 && !q) return null;

  const shown = videos.slice(0, HOME_LIMIT);

  return (
    <Box component="section" sx={{ mt: 5 }} aria-label="Aurora-Link でつながっている鯖の動画">
      <Stack direction="row" alignItems="center" justifyContent="space-between" spacing={2} sx={{ mb: 2 }}>
        <Stack direction="row" alignItems="center" spacing={1} sx={{ minWidth: 0 }}>
          <HubIcon color="primary" />
          <Typography variant="h5" component="h2" noWrap>
            ほかの鯖の動画
          </Typography>
        </Stack>
        <Button component={RouterLink} to="/aurora" size="small">
          すべて見る
        </Button>
      </Stack>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        Aurora-Link でつながっている {status?.peers_online ?? 0} 台の鯖で公開されている動画です。
      </Typography>

      {loading ? (
        <Box sx={{ display: 'flex', justifyContent: 'center', my: 3 }}>
          <CircularProgress size={24} />
        </Box>
      ) : failed ? (
        <Typography variant="body2" color="text.secondary">
          いまはほかの鯖の動画を読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。
        </Typography>
      ) : shown.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          ほかの鯖には見つかりませんでした。
        </Typography>
      ) : (
        <>
          <Box sx={GRID_SX}>
            {shown.map((v) => (
              <Box key={`${v.node_id}/${v.id}`}>
                <AuroraVideoCard video={v} peerName={peerName(v)} />
              </Box>
            ))}
          </Box>
          {partial && (
            <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1 }}>
              読み込めなかった鯖があります。
            </Typography>
          )}
        </>
      )}
    </Box>
  );
};

export default AuroraHomeSection;
