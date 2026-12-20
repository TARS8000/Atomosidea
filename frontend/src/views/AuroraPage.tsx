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
import AuroraTimeline, { mergeTimeline } from '../components/AuroraTimeline';
import AuroraTeamCard from '../components/AuroraTeamCard';
import {
  AuroraApp,
  AuroraAppKind,
  AuroraPeerError,
  AuroraPeerSummary,
  AuroraPublicStatus,
  AuroraMusic,
  AuroraTeam,
  AuroraVideo,
  MAX_QUERY_LEN,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraAppErrorText,
  auroraErrorText,
  auroraMusicErrorText,
  auroraTeamErrorText,
  errorStatus as errorStatusOf,
  formatNodeId,
  isCoreMissing,
  isNodeId,
  peerDisplayNames,
  shortNodeId,
} from '../api/aurora';

// 一覧の種類（?kind=videos・?kind=games・?kind=sites・?kind=music・?kind=teams。無ければ「すべて」＝種類を混ぜた新しい順の一覧）
// チームは作品ではないので「すべて」には混ぜず、チームのタブだけで出す
type ListKind = 'all' | 'videos' | 'games' | 'sites' | 'music' | 'teams';
type AppListKind = 'games' | 'sites';
type PartKind = 'videos' | AppListKind | 'music';
const APP_KIND: Record<AppListKind, AuroraAppKind> = { games: 'game', sites: 'site' };
// 「すべて」で読む順（1 つずつ。core の集めた一覧の枠を 1 人で埋めない）と、読めなかったときの呼び名
const ALL_PARTS: { kind: PartKind; noun: string }[] = [
  { kind: 'videos', noun: '動画' },
  { kind: 'games', noun: 'ゲーム' },
  { kind: 'sites', noun: '静的サイト' },
  { kind: 'music', noun: '音楽' },
];
const isListKind = (v: string | null): v is Exclude<ListKind, 'all'> =>
  v === 'videos' || v === 'games' || v === 'sites' || v === 'music' || v === 'teams';

// 種類ごとの説明・空のときの文
const LIST_TEXT: Record<ListKind, { intro: string; empty: string; failed: string }> = {
  all: {
    intro:
      'Aurora-Link でつながっている他の Atomosidea の鯖で公開されている作品を、新しい順に並べています。ゲーム・静的サイトは相手の鯖の人が作ったもので、この鯖とは別のサイトで動きます。',
    empty: '見られるものはまだありません。',
    failed: '一覧を読み込めませんでした。',
  },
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
  music: {
    intro:
      'Aurora-Link でつながっている他の Atomosidea の鯖で公開されている音楽です。再生すると、ほかのページへ移っても画面の下の再生バーで鳴り続けます。',
    empty: '聴ける曲はまだありません。',
    failed: '音楽を読み込めませんでした。',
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
 * 種類のタブ（最初は「すべて」＝種類を混ぜた新しい順。この鯖のトップページと同じ）・鯖ごとの絞り込み・検索で表示する。状態の帯で「使われていない・止まっている・孤立中・オンラインの鯖の数」を知らせる。
 * ゲーム・静的サイトのタブは、この鯖でほかの鯖のアプリを見られるとき（status.apps.enabled）だけ出す（Docs/AuroraLink.md 4.13.10）。
 * 音楽のタブは、ほかの鯖の音楽を聴けるとき（status.music.enabled）だけ出す。曲はサイト全体のプレイヤー（画面の下の再生バー）で鳴らす。
 * チームのタブは、ほかの鯖のチームを見られるとき（status.teams.enabled）だけ出す（4.15.6）。
 */
const AuroraPage = () => {
  const { user } = useAuth();
  const [searchParams, setSearchParams] = useSearchParams();
  // 絞り込む鯖（?node=）。形が違えば絞り込まない
  const nodeParam = searchParams.get('node') ?? '';
  const node = isNodeId(nodeParam) ? nodeParam : '';
  // 種類（?kind=）。無い・知らない値は「すべて」
  const kindParam = searchParams.get('kind');
  const wantedKind: ListKind = isListKind(kindParam) ? kindParam : 'all';

  const [status, setStatus] = useState<AuroraPublicStatus | null>(null);
  const [statusError, setStatusError] = useState('');
  const [peers, setPeers] = useState<AuroraPeerSummary[]>([]);
  const [videos, setVideos] = useState<AuroraVideo[]>([]);
  const [apps, setApps] = useState<AuroraApp[]>([]);
  const [teams, setTeams] = useState<AuroraTeam[]>([]);
  const [music, setMusic] = useState<AuroraMusic[]>([]);
  const [peerErrors, setPeerErrors] = useState<AuroraPeerError[]>([]);
  const [videosLoading, setVideosLoading] = useState(false);
  const [videosError, setVideosError] = useState('');
  // 「すべて」で読めなかった種類（ほかの種類は出す）
  const [failedParts, setFailedParts] = useState<string[]>([]);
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
  const musicUsable = usable && !!status?.music.enabled;
  // 「すべて」（種類を混ぜた一覧）は、動画のほかにゲーム・静的サイトか音楽を見られるときだけ
  const mixedUsable = appsUsable || musicUsable;
  // 見られない種類の ?kind= が付いていれば、「すべて」（混ぜられないときは動画）を出す
  const fallbackKind: ListKind = mixedUsable ? 'all' : 'videos';
  const kind: ListKind =
    wantedKind === 'teams'
      ? teamsUsable ? 'teams' : fallbackKind
      : wantedKind === 'music'
        ? musicUsable ? 'music' : fallbackKind
        : wantedKind === 'games' || wantedKind === 'sites'
          ? appsUsable ? wantedKind : fallbackKind
          : wantedKind === 'all' ? fallbackKind : wantedKind;
  // 動画のほかに見られる種類が無いときは動画だけ（タブも出さない）
  const showTabs = appsUsable || teamsUsable || musicUsable;

  // 一覧（種類・鯖・検索語が変わるたびに取り直す。前の読み込みは取り消す）
  useEffect(() => {
    setVideos([]);
    setApps([]);
    setTeams([]);
    setMusic([]);
    setPeerErrors([]);
    setFailedParts([]);
    if (!usable) return;
    const ctrl = new AbortController();
    setVideosLoading(true);
    setVideosError('');
    const loadVideos = () =>
      node ? auroraApi.peerVideos(node, query, ctrl.signal) : auroraApi.videos(query, ctrl.signal);
    const loadApps = (k: AppListKind) =>
      node ? auroraApi.peerApps(APP_KIND[k], node, query, ctrl.signal) : auroraApi.apps(APP_KIND[k], query, ctrl.signal);
    const loadMusic = () => (node ? auroraApi.peerMusic(node, query, ctrl.signal) : auroraApi.music(query, ctrl.signal));
    // 1 つの種類の読めなかった理由
    const errorText = (err: unknown, k: Exclude<ListKind, 'all'>) => {
      if (isCoreMissing(err)) return NOT_IN_USE_TEXT;
      if (k === 'music') {
        return node && errorStatusOf(err) === 404 ? 'その鯖は見つからないか、今は聴けません。' : auroraMusicErrorText(err);
      }
      if (k === 'teams') {
        return node && errorStatusOf(err) === 404 ? 'その鯖は見つからないか、今は見られません。' : auroraTeamErrorText(err);
      }
      if (k === 'videos') {
        return auroraErrorText(err, LIST_TEXT.videos.failed, {
          403: 'この鯖の動画は今は見られません。',
          404: node ? 'その鯖は見つからないか、今は見られません。' : '見つかりません。',
        });
      }
      return node && errorStatusOf(err) === 404
        ? 'その鯖は見つからないか、今は見られません。'
        : auroraAppErrorText(err, APP_KIND[k]);
    };
    // 読めなかった鯖（種類をまたいで同じ鯖は 1 度だけ）
    const addPeerErrors = (errs: AuroraPeerError[]) =>
      setPeerErrors((prev) => [...prev, ...errs.filter((e) => !prev.some((p) => p.node_id === e.node_id))]);

    (async () => {
      if (kind !== 'all') {
        try {
          if (kind === 'videos') {
            const res = await loadVideos();
            setVideos(res.videos);
            addPeerErrors(res.errors);
          } else if (kind === 'teams') {
            const res = await (node ? auroraApi.peerTeams(node, query, ctrl.signal) : auroraApi.teams(query, ctrl.signal));
            // 新しい順（1 つの鯖の一覧も同じ並びにする）
            setTeams([...res.teams].sort((a, b) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0)));
            addPeerErrors(res.errors);
          } else if (kind === 'music') {
            const res = await loadMusic();
            setMusic(res.music);
            addPeerErrors(res.errors);
          } else {
            const res = await loadApps(kind);
            setApps(res.apps);
            addPeerErrors(res.errors);
          }
        } catch (err) {
          if (axios.isCancel(err) || ctrl.signal.aborted) return;
          setVideosError(errorText(err, kind));
        }
      } else {
        // 「すべて」：動画 → ゲーム → 静的サイト → 音楽の順に 1 つずつ読み、読めた分から混ぜて出す（見られない種類は読まない）。
        // 1 つの種類が読めなくてもほかは出す（その鯖が見せていない種類の 403・404 は、鯖を絞っているときは何も言わない）
        const failed: string[] = [];
        let firstError: unknown = null;
        const parts = ALL_PARTS.filter((p) => (p.kind === 'music' ? musicUsable : p.kind === 'videos' || appsUsable));
        for (const part of parts) {
          if (ctrl.signal.aborted) return;
          try {
            if (part.kind === 'videos') {
              const res = await loadVideos();
              if (ctrl.signal.aborted) return;
              setVideos(res.videos);
              addPeerErrors(res.errors);
            } else if (part.kind === 'music') {
              const res = await loadMusic();
              if (ctrl.signal.aborted) return;
              setMusic(res.music);
              addPeerErrors(res.errors);
            } else {
              const res = await loadApps(part.kind);
              if (ctrl.signal.aborted) return;
              setApps((prev) => [...prev, ...res.apps]);
              addPeerErrors(res.errors);
            }
          } catch (err) {
            if (axios.isCancel(err) || ctrl.signal.aborted) return;
            if (isCoreMissing(err)) {
              setVideosError(NOT_IN_USE_TEXT);
              break;
            }
            const st = errorStatusOf(err);
            if (node && (st === 403 || st === 404)) continue;
            // 音楽を知らない古い core（/api/aurora/music が 404）では、音楽が無いだけとして何も言わない
            if (part.kind === 'music' && st === 404) continue;
            failed.push(part.noun);
            firstError ??= err;
          }
        }
        if (ctrl.signal.aborted) return;
        if (failed.length === parts.length && firstError) {
          setVideosError(errorText(firstError, 'videos'));
        } else {
          setFailedParts(failed);
        }
      }
      if (!ctrl.signal.aborted) setVideosLoading(false);
    })();
    return () => ctrl.abort();
  }, [usable, appsUsable, musicUsable, kind, node, query, reloadKey]);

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
    if (k === 'all') next.delete('kind');
    else next.set('kind', k);
    setSearchParams(next, { replace: true });
  };

  // 鯖のチップは、その種類を見てよい鯖だけ（動画は videos、ゲーム・静的サイトは apps、音楽は music、すべてはどれか）
  const kindPeers = useMemo(
    () =>
      peers.filter((p) =>
        kind === 'all'
          ? p.videos || (appsUsable && p.apps) || (musicUsable && p.music)
          : kind === 'videos'
            ? p.videos
            : kind === 'teams'
              ? p.teams
              : kind === 'music'
                ? p.music
                : p.apps,
      ),
    [peers, kind, appsUsable, musicUsable],
  );
  // 混ぜて新しい順に（1 つの種類だけのときも同じ並び）
  const items = useMemo(() => mergeTimeline(videos, apps, music), [videos, apps, music]);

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
    // ゲーム・静的サイトのタブではアプリを、チームのタブではチームを、音楽のタブでは音楽を見られる鯖の数（すべては多いもの）
    const online =
      kind === 'videos'
        ? status.peers_online
        : kind === 'all'
          ? Math.max(status.peers_online, status.apps.peers_online, status.music.peers_online)
          : kind === 'teams'
            ? status.teams.peers_online
            : kind === 'music'
              ? status.music.peers_online
              : status.apps.peers_online;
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
            variant="scrollable"
            scrollButtons={false}
            sx={{ mb: 2, borderBottom: 1, borderColor: 'divider', '& .MuiTab-root': { minWidth: { xs: 0, sm: 90 }, px: { xs: 1.5, sm: 2 } } }}
          >
            {mixedUsable && <Tab label="すべて" value="all" />}
            <Tab label="動画" value="videos" />
            {appsUsable && <Tab label="ゲーム" value="games" />}
            {appsUsable && <Tab label="静的サイト" value="sites" />}
            {musicUsable && <Tab label="音楽" value="music" />}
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

            {failedParts.length > 0 && (
              <Alert severity="warning" sx={{ mb: 2 }}>
                いまは{failedParts.join('・')}を読み込めませんでした。
              </Alert>
            )}

            {videosError ? (
              <Alert severity="error">{videosError}</Alert>
            ) : kind === 'teams' ? (
              teams.length > 0 ? (
                <Grid container spacing={3}>
                  {teams.map((t) => (
                    <Grid item key={`${t.node_id}/${t.token}`} xs={12} sm={6} md={4} lg={3}>
                      <AuroraTeamCard team={t} peerName={displayNames.get(t.node_id) || t.node_name || peerName(t.node_id)} />
                    </Grid>
                  ))}
                </Grid>
              ) : videosLoading ? null : (
                <Typography color="text.secondary">{query ? '見つかりませんでした。' : LIST_TEXT.teams.empty}</Typography>
              )
            ) : items.length > 0 ? (
              <AuroraTimeline items={items} peerName={(x) => displayNames.get(x.node_id) || x.node_name || peerName(x.node_id)} />
            ) : videosLoading ? null : (
              <Typography color="text.secondary">{query ? '見つかりませんでした。' : LIST_TEXT[kind].empty}</Typography>
            )}
            {videosLoading && !videosError && (
              <Box sx={{ display: 'flex', justifyContent: 'center', my: 4 }}>
                <CircularProgress />
              </Box>
            )}
          </>
        )}
      </Box>
    </Container>
  );
};

export default AuroraPage;
