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
  Tab,
  Tabs,
  TextField,
  Typography,
} from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import { useAuth } from '../context/AuthContext';
import AuroraVideoCard from '../components/AuroraVideoCard';
import AuroraAppCard from '../components/AuroraAppCard';
import AuroraTeamCard from '../components/AuroraTeamCard';
import {
  AuroraApp,
  AuroraAppKind,
  AuroraPeerError,
  AuroraPeerSummary,
  AuroraPublicStatus,
  AuroraTeam,
  AuroraVideo,
  MAX_QUERY_LEN,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraAppErrorText,
  auroraErrorText,
  auroraTeamErrorText,
  errorStatus as errorStatusOf,
  formatNodeId,
  isCoreMissing,
  isNodeId,
  peerDisplayNames,
  shortNodeId,
} from '../api/aurora';

// 一覧の種類（?kind=games・?kind=sites・?kind=teams。無ければ動画）
type ListKind = 'videos' | 'games' | 'sites' | 'teams';
type AppListKind = 'games' | 'sites';
const APP_KIND: Record<AppListKind, AuroraAppKind> = { games: 'game', sites: 'site' };

// 種類ごとの説明・空のときの文
const LIST_TEXT: Record<ListKind, { intro: string; empty: string; failed: string }> = {
  videos: {
    intro: 'Aurora-Link でつながっている他の Atomosidea の鯖で公開されている動画です。',
    empty: '見られる動画はまだありません。',
    failed: '動画を読み込めませんでした。',
  },
  games: {
    intro:
      'Aurora-Link でつながっている他の Atomosidea の鯖で公開されているゲームです。相手の鯖の人が作ったもので、この鯖とは別のサイトで動きます。',
    empty: '見られるゲームはまだありません。',
    failed: 'ゲームを読み込めませんでした。',
  },
  sites: {
    intro:
      'Aurora-Link でつながっている他の Atomosidea の鯖で公開されている静的サイトです。相手の鯖の人が作ったもので、この鯖とは別のサイトで動きます。',
    empty: '見られる静的サイトはまだありません。',
    failed: '静的サイトを読み込めませんでした。',
  },
  teams: {
    intro:
      'Aurora-Link でつながっている他の Atomosidea の鯖の公開チームです。この鯖からは読むだけで、加入・投稿はできません。',
    empty: '見られるチームはまだありません。',
    failed: 'チームを読み込めませんでした。',
  },
};

/**
 * Aurora-Link の一覧（/aurora）。Aurora-Link でつながっている他の鯖の公開動画（と、使えるときはゲーム・静的サイト）を、
 * 種類のタブ・鯖ごとの絞り込み・検索で表示する。状態の帯で「使われていない・止まっている・孤立中・オンラインの鯖の数」を知らせる。
 * ゲーム・静的サイトのタブは、この鯖でほかの鯖のアプリを見られるとき（status.apps.enabled）だけ出す（Docs/AuroraLink.md 4.13.10）。
 * チームのタブは、ほかの鯖のチームを見られるとき（status.teams.enabled）だけ出す（4.15.6）。
 */
const AuroraPage = () => {
  const { user } = useAuth();
  const [searchParams, setSearchParams] = useSearchParams();
  // 絞り込む鯖（?node=）。形が違えば絞り込まない
  const nodeParam = searchParams.get('node') ?? '';
  const node = isNodeId(nodeParam) ? nodeParam : '';
  // 種類（?kind=）。知らない値は動画
  const kindParam = searchParams.get('kind');
  const wantedKind: ListKind =
    kindParam === 'games' || kindParam === 'sites' || kindParam === 'teams' ? kindParam : 'videos';

  const [status, setStatus] = useState<AuroraPublicStatus | null>(null);
  const [statusError, setStatusError] = useState('');
  const [peers, setPeers] = useState<AuroraPeerSummary[]>([]);
  const [videos, setVideos] = useState<AuroraVideo[]>([]);
  const [apps, setApps] = useState<AuroraApp[]>([]);
  const [teams, setTeams] = useState<AuroraTeam[]>([]);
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
  const appsUsable = usable && !!status?.apps.enabled;
  const teamsUsable = usable && !!status?.teams.enabled;
  // ゲーム・静的サイト・チームを見られないのに ?kind= が付いていれば動画を出す
  const kind: ListKind =
    wantedKind === 'teams' ? (teamsUsable ? 'teams' : 'videos') : wantedKind === 'videos' || appsUsable ? wantedKind : 'videos';
  const showTabs = appsUsable || teamsUsable;

  // 一覧（種類・鯖・検索語が変わるたびに取り直す。前の読み込みは取り消す）
  useEffect(() => {
    setVideos([]);
    setApps([]);
    setTeams([]);
    setPeerErrors([]);
    if (!usable) return;
    const ctrl = new AbortController();
    setVideosLoading(true);
    setVideosError('');
    // 新しい順（1 つの鯖の一覧も同じ並びにする）
    const byNewest = <T extends { created_at: string }>(xs: T[]): T[] =>
      [...xs].sort((a, b) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0));
    const req: Promise<void> =
      kind === 'videos'
        ? (node ? auroraApi.peerVideos(node, query, ctrl.signal) : auroraApi.videos(query, ctrl.signal)).then((res) => {
            setVideos(byNewest(res.videos));
            setPeerErrors(res.errors);
          })
        : kind === 'teams'
          ? (node ? auroraApi.peerTeams(node, query, ctrl.signal) : auroraApi.teams(query, ctrl.signal)).then((res) => {
              setTeams(byNewest(res.teams));
              setPeerErrors(res.errors);
            })
          : (node
            ? auroraApi.peerApps(APP_KIND[kind], node, query, ctrl.signal)
            : auroraApi.apps(APP_KIND[kind], query, ctrl.signal)
          ).then((res) => {
            setApps(byNewest(res.apps));
            setPeerErrors(res.errors);
          });
    req
      .catch((err) => {
        if (axios.isCancel(err)) return;
        setVideos([]);
        setApps([]);
        setTeams([]);
        setPeerErrors([]);
        if (isCoreMissing(err)) {
          setVideosError(NOT_IN_USE_TEXT);
        } else if (kind === 'videos') {
          setVideosError(
            auroraErrorText(err, LIST_TEXT.videos.failed, {
              403: 'この鯖の動画は今は見られません。',
              404: node ? 'その鯖は見つからないか、今は見られません。' : '見つかりません。',
            }),
          );
        } else if (node && errorStatusOf(err) === 404) {
          setVideosError('その鯖は見つからないか、今は見られません。');
        } else if (kind === 'teams') {
          setVideosError(auroraTeamErrorText(err));
        } else {
          setVideosError(auroraAppErrorText(err, APP_KIND[kind]));
        }
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setVideosLoading(false);
      });
    return () => ctrl.abort();
  }, [usable, kind, node, query, reloadKey]);

  // 表示名（ほかの鯖・この鯖と同じ名前なら、ノード ID の頭を添える）
  const displayNames = useMemo(() => peerDisplayNames(peers, status?.name ? [status.name] : []), [peers, status?.name]);
  const peerName = useCallback((id: string) => displayNames.get(id) || `${shortNodeId(id)}…`, [displayNames]);

  const selectNode = (id: string) => {
    const next = new URLSearchParams(searchParams);
    if (id) next.set('node', id);
    else next.delete('node');
    setSearchParams(next, { replace: true });
  };

  const selectKind = (k: ListKind) => {
    const next = new URLSearchParams(searchParams);
    if (k === 'videos') next.delete('kind');
    else next.set('kind', k);
    setSearchParams(next, { replace: true });
  };

  // 鯖のチップは、その種類を見てよい鯖だけ（動画は videos、ゲーム・静的サイトは apps、チームは teams）
  const kindPeers = useMemo(
    () => peers.filter((p) => (kind === 'videos' ? p.videos : kind === 'teams' ? p.teams : p.apps)),
    [peers, kind],
  );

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
          この鯖はいま、安全のためにほかの鯖との接続を切っています（孤立中）。しばらくのあいだ他の鯖の動画などは見られません。
        </Alert>
      );
    }
    // ゲーム・静的サイトのタブではアプリを、チームのタブではチームを見られる鯖の数
    const online =
      kind === 'videos' ? status.peers_online : kind === 'teams' ? status.teams.peers_online : status.apps.peers_online;
    return (
      <Alert
        severity={online > 0 ? 'success' : 'info'}
        icon={<HubIcon />}
        action={
          <Button color="inherit" size="small" onClick={() => setReloadKey((k) => k + 1)}>
            更新
          </Button>
        }
      >
        {online > 0
          ? `${status.name || 'この鯖'} は ${online} 台の鯖とつながっています。`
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
        {showTabs && (
          <Tabs
            value={kind}
            onChange={(_e, v: ListKind) => selectKind(v)}
            aria-label="Aurora の一覧の種類"
            sx={{ mb: 2, borderBottom: 1, borderColor: 'divider' }}
          >
            <Tab label="動画" value="videos" />
            {appsUsable && <Tab label="ゲーム" value="games" />}
            {appsUsable && <Tab label="静的サイト" value="sites" />}
            {teamsUsable && <Tab label="チーム" value="teams" />}
          </Tabs>
        )}
        <Typography color="text.secondary" sx={{ mb: 2 }}>
          {LIST_TEXT[kind].intro}
        </Typography>

        <Box sx={{ mb: 3 }}>{renderStatus()}</Box>

        {usable && (
          <>
            {/* 鯖の絞り込み */}
            <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap" sx={{ mb: 2 }}>
              <Chip label="すべての鯖" color={node ? 'default' : 'primary'} onClick={() => selectNode('')} />
              {kindPeers.map((p) => (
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
            {node && !kindPeers.some((p) => p.node_id === node) && (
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
            ) : (kind === 'videos' ? videos.length : kind === 'teams' ? teams.length : apps.length) === 0 ? (
              <Typography color="text.secondary">{query ? '見つかりませんでした。' : LIST_TEXT[kind].empty}</Typography>
            ) : (
              <Grid container spacing={3}>
                {kind === 'videos'
                  ? videos.map((v) => (
                      <Grid item key={`${v.node_id}/${v.id}`} xs={12} sm={6} md={4} lg={3}>
                        <AuroraVideoCard video={v} peerName={displayNames.get(v.node_id) || v.node_name || peerName(v.node_id)} />
                      </Grid>
                    ))
                  : kind === 'teams'
                    ? teams.map((t) => (
                        <Grid item key={`${t.node_id}/${t.token}`} xs={12} sm={6} md={4} lg={3}>
                          <AuroraTeamCard team={t} peerName={displayNames.get(t.node_id) || t.node_name || peerName(t.node_id)} />
                        </Grid>
                      ))
                    : apps.map((a) => (
                      <Grid item key={`${a.node_id}/${a.id}`} xs={12} sm={6} md={4} lg={3}>
                        <AuroraAppCard app={a} peerName={displayNames.get(a.node_id) || a.node_name || peerName(a.node_id)} />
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
