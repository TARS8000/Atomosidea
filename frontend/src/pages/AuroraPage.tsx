import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link as RouterLink, useSearchParams } from 'react-router-dom';
import axios from 'axios';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Container,
  Grid,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import { useAuth } from '../context/AuthContext';
import AuroraVideoCard from '../components/AuroraVideoCard';
import {
  AuroraPeerError,
  AuroraPeerSummary,
  AuroraPublicStatus,
  AuroraVideo,
  MAX_QUERY_LEN,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraErrorText,
  formatNodeId,
  isCoreMissing,
  isNodeId,
  peerDisplayNames,
  shortNodeId,
} from '../api/aurora';

/**
 * Aurora-Link の動画一覧（/aurora）。Aurora-Link でつながっている他の鯖の公開動画を、鯖ごとの絞り込みと検索で表示する。
 * 状態の帯で「使われていない・止まっている・孤立中・オンラインの鯖の数」を知らせる。
 */
const AuroraPage = () => {
  const { user } = useAuth();
  const [searchParams, setSearchParams] = useSearchParams();
  // 絞り込む鯖（?node=）。形が違えば絞り込まない
  const nodeParam = searchParams.get('node') ?? '';
  const node = isNodeId(nodeParam) ? nodeParam : '';

  const [status, setStatus] = useState<AuroraPublicStatus | null>(null);
  const [statusError, setStatusError] = useState('');
  const [peers, setPeers] = useState<AuroraPeerSummary[]>([]);
  const [videos, setVideos] = useState<AuroraVideo[]>([]);
  const [peerErrors, setPeerErrors] = useState<AuroraPeerError[]>([]);
  const [videosLoading, setVideosLoading] = useState(false);
  const [videosError, setVideosError] = useState('');
  const [searchTerm, setSearchTerm] = useState('');
  // 入力が 500ms 止まった時点で確定する検索語
  const [query, setQuery] = useState('');
  // 「読み込み直す」で増やし、状態と一覧を取り直す
  const [reloadKey, setReloadKey] = useState(0);

  useEffect(() => {
    const t = setTimeout(() => setQuery(searchTerm.trim()), 500);
    return () => clearTimeout(t);
  }, [searchTerm]);

  // 状態と、見られる鯖の一覧
  useEffect(() => {
    let cancelled = false;
    (async () => {
      setStatusError('');
      try {
        const st = await auroraApi.status();
        if (cancelled) return;
        setStatus(st);
        if (st.available && st.enabled && !st.isolated) {
          try {
            const ps = await auroraApi.peers();
            if (!cancelled) setPeers(ps);
          } catch (err) {
            if (!cancelled) setPeers([]);
            console.warn('[Aurora] Failed to load peers:', err);
          }
        } else {
          setPeers([]);
        }
      } catch (err) {
        if (cancelled) return;
        setStatus(null);
        setStatusError(auroraErrorText(err, 'Aurora-Link の状態を読み込めませんでした。'));
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [reloadKey]);

  const usable = !!status && status.available && status.enabled && !status.isolated;

  // 動画の一覧（鯖・検索語が変わるたびに取り直す。前の読み込みは取り消す）
  useEffect(() => {
    if (!usable) {
      setVideos([]);
      setPeerErrors([]);
      return;
    }
    const ctrl = new AbortController();
    setVideosLoading(true);
    setVideosError('');
    const req = node ? auroraApi.peerVideos(node, query, ctrl.signal) : auroraApi.videos(query, ctrl.signal);
    req
      .then((res) => {
        // 新しい順（1 つの鯖の一覧も同じ並びにする）
        const sorted = [...res.videos].sort((a, b) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0));
        setVideos(sorted);
        setPeerErrors(res.errors);
      })
      .catch((err) => {
        if (axios.isCancel(err)) return;
        setVideos([]);
        setPeerErrors([]);
        if (isCoreMissing(err)) {
          setVideosError(NOT_IN_USE_TEXT);
        } else {
          setVideosError(
            auroraErrorText(err, '動画を読み込めませんでした。', {
              403: 'この鯖の動画は今は見られません。',
              404: node ? 'その鯖は見つからないか、今は見られません。' : '見つかりません。',
            }),
          );
        }
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setVideosLoading(false);
      });
    return () => ctrl.abort();
  }, [usable, node, query, reloadKey]);

  // 表示名（ほかの鯖・この鯖と同じ名前なら、ノード ID の頭を添える）
  const displayNames = useMemo(() => peerDisplayNames(peers, status?.name ? [status.name] : []), [peers, status?.name]);
  const peerName = useCallback((id: string) => displayNames.get(id) || `${shortNodeId(id)}…`, [displayNames]);

  const selectNode = (id: string) => {
    const next = new URLSearchParams(searchParams);
    if (id) next.set('node', id);
    else next.delete('node');
    setSearchParams(next, { replace: true });
  };

  const failedNames = useMemo(() => peerErrors.map((e) => peerName(e.node_id)).join('、'), [peerErrors, peerName]);

  // 状態の帯
  const renderStatus = () => {
    if (statusError) {
      return (
        <Alert
          severity="error"
          action={<Button color="inherit" size="small" onClick={() => setReloadKey((k) => k + 1)}>再読み込み</Button>}
        >
          {statusError}
        </Alert>
      );
    }
    if (!status) return <CircularProgress size={24} />;
    if (!status.installed) return <Alert severity="info">{NOT_IN_USE_TEXT}</Alert>;
    if (!status.available) return <Alert severity="warning">Aurora-Link にいま届きません。少し待ってから、もう一度開いてください。</Alert>;
    if (!status.enabled) return <Alert severity="info">Aurora-Link はいま止まっています（この鯖の管理者が止めています）。</Alert>;
    if (status.isolated) {
      return (
        <Alert severity="warning">
          この鯖はいま、安全のためにほかの鯖との接続を切っています（孤立中）。しばらくのあいだ他の鯖の動画は見られません。
        </Alert>
      );
    }
    return (
      <Alert
        severity={status.peers_online > 0 ? 'success' : 'info'}
        icon={<HubIcon />}
        action={
          <Button color="inherit" size="small" onClick={() => setReloadKey((k) => k + 1)}>
            更新
          </Button>
        }
      >
        {status.peers_online > 0
          ? `${status.name || 'この鯖'} は ${status.peers_online} 台の鯖とつながっています。`
          : 'いまつながっている鯖はありません。'}
      </Alert>
    );
  };

  return (
    <Container maxWidth="lg">
      <Box sx={{ my: 4 }}>
        <Stack direction="row" alignItems="center" justifyContent="space-between" sx={{ mb: 1 }} spacing={2}>
          <Typography variant="h4" component="h1">Aurora</Typography>
          {user?.isAdmin && (
            <Button component={RouterLink} to="/admin/aurora" size="small">
              Aurora-Link の設定
            </Button>
          )}
        </Stack>
        <Typography color="text.secondary" sx={{ mb: 2 }}>
          Aurora-Link でつながっている他の Atomosidea の鯖で公開されている動画です。
        </Typography>

        <Box sx={{ mb: 3 }}>{renderStatus()}</Box>

        {usable && (
          <>
            {/* 鯖の絞り込み */}
            <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap" sx={{ mb: 2 }}>
              <Chip label="すべての鯖" color={node ? 'default' : 'primary'} onClick={() => selectNode('')} />
              {peers.map((p) => (
                <Chip
                  key={p.node_id}
                  label={peerName(p.node_id)}
                  title={formatNodeId(p.node_id)}
                  color={node === p.node_id ? 'primary' : 'default'}
                  variant={p.online ? 'filled' : 'outlined'}
                  icon={
                    <Box
                      component="span"
                      sx={{ width: 8, height: 8, borderRadius: '50%', bgcolor: p.online ? 'success.main' : 'grey.400' }}
                    />
                  }
                  onClick={() => selectNode(p.node_id)}
                />
              ))}
            </Stack>
            {node && !peers.some((p) => p.node_id === node) && (
              <Alert severity="info" sx={{ mb: 2 }}>
                絞り込んでいる鯖（{formatNodeId(node)}）は、いまの一覧にありません。
              </Alert>
            )}

            <TextField
              label="検索"
              variant="outlined"
              fullWidth
              value={searchTerm}
              onChange={(e) => setSearchTerm(e.target.value)}
              inputProps={{ maxLength: MAX_QUERY_LEN }}
              sx={{ mb: 3 }}
            />

            {peerErrors.length > 0 && (
              <Alert severity="warning" sx={{ mb: 2 }}>
                読み込めなかった鯖があります：{failedNames}
              </Alert>
            )}

            {videosLoading ? (
              <Box sx={{ display: 'flex', justifyContent: 'center', my: 4 }}>
                <CircularProgress />
              </Box>
            ) : videosError ? (
              <Alert severity="error">{videosError}</Alert>
            ) : videos.length === 0 ? (
              <Typography color="text.secondary">
                {query ? '見つかりませんでした。' : '見られる動画はまだありません。'}
              </Typography>
            ) : (
              <Grid container spacing={3}>
                {videos.map((v) => (
                  <Grid item key={`${v.node_id}/${v.id}`} xs={12} sm={6} md={4} lg={3}>
                    <AuroraVideoCard video={v} peerName={displayNames.get(v.node_id) || v.node_name || peerName(v.node_id)} />
                  </Grid>
                ))}
              </Grid>
            )}
          </>
        )}
      </Box>
    </Container>
  );
};

export default AuroraPage;
