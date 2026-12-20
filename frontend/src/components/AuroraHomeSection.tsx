import { ReactNode, useCallback, useEffect, useMemo, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import axios from 'axios';
import { Box, Button, CircularProgress, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import {
  AuroraApp,
  AuroraAppKind,
  AuroraMusic,
  AuroraPeerSummary,
  AuroraPublicStatus,
  AuroraVideo,
  MAX_QUERY_LEN,
  auroraApi,
  errorStatus,
  peerDisplayNames,
  shortNodeId,
} from '../api/aurora';
import AuroraTimeline, { mergeTimeline } from './AuroraTimeline';

// トップページに出す件数（続きは /aurora で見る）。「すべて」は種類を混ぜて新しい順にこの件数まで
const HOME_LIMIT = 8;
const HOME_MIXED_LIMIT = 12;

type HomeKind = 'videos' | AuroraAppKind | 'music';

// トップページのタブ（0 すべて・1 動画・2 ゲーム・3 静的サイト・4 音楽）ごとに出す一覧（「すべて」はこの順に 1 つずつ読む）
const KINDS_FOR_TAB: Record<number, HomeKind[]> = {
  0: ['videos', 'game', 'site', 'music'],
  1: ['videos'],
  2: ['game'],
  3: ['site'],
  4: ['music'],
};

// 一覧ごとの見出し・説明・「すべて見る」の行き先・読めないときの文
const KIND_TEXT: Record<HomeKind, { title: string; noun: string; to: string; failed: string; empty: string }> = {
  videos: {
    title: 'ほかの鯖の動画',
    noun: '動画',
    to: '/aurora?kind=videos',
    failed: 'いまはほかの鯖の動画を読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。',
    empty: 'ほかの鯖には見つかりませんでした。',
  },
  game: {
    title: 'ほかの鯖のゲーム',
    noun: 'ゲーム',
    to: '/aurora?kind=games',
    failed: 'いまはほかの鯖のゲームを読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。',
    empty: 'ほかの鯖には見つかりませんでした。',
  },
  site: {
    title: 'ほかの鯖の静的サイト',
    noun: '静的サイト',
    to: '/aurora?kind=sites',
    failed: 'いまはほかの鯖の静的サイトを読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。',
    empty: 'ほかの鯖には見つかりませんでした。',
  },
  music: {
    title: 'ほかの鯖の音楽',
    noun: '音楽',
    to: '/aurora?kind=music',
    failed: 'いまはほかの鯖の音楽を読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。',
    empty: 'ほかの鯖には見つかりませんでした。',
  },
};

// 1 つの一覧の読み込みの様子（まだ読んでいないものは持たない）
type Result =
  | { state: 'loading' }
  | { state: 'failed' }
  | { state: 'done'; videos: AuroraVideo[]; apps: AuroraApp[]; music: AuroraMusic[]; partial: boolean };

const byNewest = <T extends { created_at: string }>(xs: T[]): T[] =>
  [...xs].sort((a, b) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0));

/**
 * トップページの「Aurora-Link でつながっている鯖の動画・ゲーム・静的サイト・音楽」（Docs/AuroraLink.md 4.10・4.13.10）。
 * tab はトップページのタブ（0 すべて・1 動画・2 ゲーム・3 静的サイト・4 音楽）。「すべて」では 4 つの一覧を動画 → ゲーム → 静的サイト → 音楽の順に、
 * 前が終わってから次を読み（core の集めた一覧の枠を 1 人で埋めない）、この鯖の一覧と同じく種類を混ぜて新しい順に 1 つに並べる
 * （読めた分から混ぜて出す）。ほかのタブでは、その種類の一覧を 1 つ出す。
 * Aurora-Link が無い・止まっている・孤立中・つながっている鯖が無い（ゲーム・静的サイトはほかの鯖のアプリを見られない）ときは
 * その一覧を出さない（トップページを邪魔しない）。query はトップページの検索語（確定したもの）。同じ語でほかの鯖も探す。
 */
const AuroraHomeSection = ({ query, tab }: { query: string; tab: number }) => {
  const [status, setStatus] = useState<AuroraPublicStatus | null>(null);
  const [peers, setPeers] = useState<AuroraPeerSummary[]>([]);
  const [results, setResults] = useState<Partial<Record<HomeKind, Result>>>({});

  const videosUsable = !!status && status.available && status.enabled && !status.isolated && status.peers_online > 0;
  const appsUsable =
    !!status && status.available && status.enabled && !status.isolated && status.apps.enabled && status.apps.peers_online > 0;
  const musicUsable =
    !!status && status.available && status.enabled && !status.isolated && status.music.enabled && status.music.peers_online > 0;

  // 状態と鯖の名前（最初に 1 回）。読めなければ何も出さない
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const st = await auroraApi.status();
        if (cancelled) return;
        setStatus(st);
        const anyUsable =
          st.available &&
          st.enabled &&
          !st.isolated &&
          (st.peers_online > 0 || (st.apps.enabled && st.apps.peers_online > 0) || (st.music.enabled && st.music.peers_online > 0));
        if (anyUsable) {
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

  const q = query.trim().slice(0, MAX_QUERY_LEN);
  const kinds = useMemo(
    () => (KINDS_FOR_TAB[tab] ?? []).filter((k) => (k === 'videos' ? videosUsable : k === 'music' ? musicUsable : appsUsable)),
    [tab, videosUsable, appsUsable, musicUsable],
  );
  const kindsKey = kinds.join(',');

  // 一覧（タブ・検索語が変わるたびに取り直す。前の読み込みは取り消す）。1 つずつ順に読む
  useEffect(() => {
    setResults({});
    if (kinds.length === 0) return;
    const ctrl = new AbortController();
    (async () => {
      for (const k of kinds) {
        if (ctrl.signal.aborted) return;
        setResults((r) => ({ ...r, [k]: { state: 'loading' } }));
        try {
          let next: Result;
          if (k === 'videos') {
            const res = await auroraApi.videos(q, ctrl.signal);
            next = { state: 'done', videos: byNewest(res.videos), apps: [], music: [], partial: res.errors.length > 0 };
          } else if (k === 'music') {
            const res = await auroraApi.music(q, ctrl.signal);
            next = { state: 'done', videos: [], apps: [], music: byNewest(res.music), partial: res.errors.length > 0 };
          } else {
            const res = await auroraApi.apps(k, q, ctrl.signal);
            next = { state: 'done', videos: [], apps: byNewest(res.apps), music: [], partial: res.errors.length > 0 };
          }
          if (!ctrl.signal.aborted) setResults((r) => ({ ...r, [k]: next }));
        } catch (err) {
          if (axios.isCancel(err) || ctrl.signal.aborted) return;
          // 音楽を知らない古い core（/api/aurora/music が 404）は、曲が無いのと同じに扱う
          if (k === 'music' && errorStatus(err) === 404) {
            setResults((r) => ({ ...r, [k]: { state: 'done', videos: [], apps: [], music: [], partial: false } }));
            continue;
          }
          // 混んでいる（503）などで読めないときは、トップページでは小さく知らせるだけにする（次の一覧は読む）
          setResults((r) => ({ ...r, [k]: { state: 'failed' } }));
        }
      }
    })();
    return () => ctrl.abort();
    // kinds は kindsKey で見る（配列は描くたびに作り直される）
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [kindsKey, q]);

  // 表示名（ほかの鯖・この鯖と同じ名前なら、ノード ID の頭を添える）
  const displayNames = useMemo(() => peerDisplayNames(peers, status?.name ? [status.name] : []), [peers, status?.name]);
  const peerName = useCallback(
    (v: { node_id: string; node_name: string }) => displayNames.get(v.node_id) || v.node_name || `${shortNodeId(v.node_id)}…`,
    [displayNames],
  );

  if (!status || kinds.length === 0) return null;

  // 「すべて」：動画・ゲーム・静的サイト・音楽を混ぜて 1 つの一覧にする
  if (tab === 0) {
    const done = kinds.map((k) => results[k]).filter((r): r is Extract<Result, { state: 'done' }> => r?.state === 'done');
    const loading = kinds.some((k) => !results[k] || results[k]?.state === 'loading');
    const failedKinds = kinds.filter((k) => results[k]?.state === 'failed');
    const items = mergeTimeline(
      done.flatMap((r) => r.videos),
      done.flatMap((r) => r.apps),
      done.flatMap((r) => r.music),
    ).slice(0, HOME_MIXED_LIMIT);
    // 読み終わって 1 件も無く、検索もしていないなら場所を取らない（読めなかったときは小さく知らせる）
    if (!loading && items.length === 0 && !q && failedKinds.length === 0) return null;
    const peersOnline = Math.max(
      videosUsable ? status.peers_online : 0,
      appsUsable ? status.apps.peers_online : 0,
      musicUsable ? status.music.peers_online : 0,
    );
    const nouns = [videosUsable && '動画', appsUsable && 'ゲーム・静的サイト', musicUsable && '音楽'].filter(Boolean).join('・');
    return (
      <Box component="section" sx={{ mt: 5 }} aria-label="Aurora-Link でつながっている鯖の新着">
        <Stack direction="row" alignItems="center" justifyContent="space-between" spacing={2} sx={{ mb: 2 }}>
          <Stack direction="row" alignItems="center" spacing={1} sx={{ minWidth: 0 }}>
            <HubIcon color="primary" />
            <Typography variant="h5" component="h2" noWrap>
              ほかの鯖の新着
            </Typography>
          </Stack>
          <Button component={RouterLink} to="/aurora" size="small">
            すべて見る
          </Button>
        </Stack>
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          Aurora-Link でつながっている {peersOnline} 台の鯖で公開されている{nouns}です。
          {appsUsable && 'ゲーム・静的サイトは相手の鯖の人が作ったもので、この鯖とは別のサイトで動きます。'}
        </Typography>
        {items.length > 0 ? (
          <AuroraTimeline items={items} peerName={peerName} />
        ) : loading ? null : (
          <Typography variant="body2" color="text.secondary">
            {failedKinds.length > 0
              ? 'いまはほかの鯖の一覧を読み込めませんでした。少し待ってから開き直すか、「すべて見る」から見てください。'
              : 'ほかの鯖には見つかりませんでした。'}
          </Typography>
        )}
        {loading && (
          <Box sx={{ display: 'flex', justifyContent: 'center', my: 3 }}>
            <CircularProgress size={24} />
          </Box>
        )}
        {(failedKinds.length > 0 && items.length > 0) || done.some((r) => r.partial) ? (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1 }}>
            {failedKinds.length > 0
              ? `いまは${failedKinds.map((k) => KIND_TEXT[k].noun).join('・')}を読み込めませんでした。`
              : '読み込めなかった鯖があります。'}
          </Typography>
        ) : null}
      </Box>
    );
  }

  const blocks = kinds
    .map((k) => {
      const r = results[k];
      // まだ読んでいない一覧は場所を取らない
      if (!r) return null;
      // 検索していないのに 1 件も無いときも場所を取らない
      if (r.state === 'done' && r.videos.length === 0 && r.apps.length === 0 && r.music.length === 0 && !q) return null;
      const text = KIND_TEXT[k];
      const peersOnline = k === 'videos' ? status.peers_online : k === 'music' ? status.music.peers_online : status.apps.peers_online;
      let body: ReactNode;
      if (r.state === 'loading') {
        body = (
          <Box sx={{ display: 'flex', justifyContent: 'center', my: 3 }}>
            <CircularProgress size={24} />
          </Box>
        );
      } else if (r.state === 'failed') {
        body = (
          <Typography variant="body2" color="text.secondary">
            {text.failed}
          </Typography>
        );
      } else if (r.videos.length === 0 && r.apps.length === 0 && r.music.length === 0) {
        body = (
          <Typography variant="body2" color="text.secondary">
            {text.empty}
          </Typography>
        );
      } else {
        body = (
          <>
            <AuroraTimeline
              items={mergeTimeline(r.videos.slice(0, HOME_LIMIT), r.apps.slice(0, HOME_LIMIT), r.music.slice(0, HOME_LIMIT))}
              peerName={peerName}
            />
            {r.partial && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1 }}>
                読み込めなかった鯖があります。
              </Typography>
            )}
          </>
        );
      }
      return (
        <Box key={k} component="section" sx={{ mt: 5 }} aria-label={`Aurora-Link でつながっている鯖の${text.noun}`}>
          <Stack direction="row" alignItems="center" justifyContent="space-between" spacing={2} sx={{ mb: 2 }}>
            <Stack direction="row" alignItems="center" spacing={1} sx={{ minWidth: 0 }}>
              <HubIcon color="primary" />
              <Typography variant="h5" component="h2" noWrap>
                {text.title}
              </Typography>
            </Stack>
            <Button component={RouterLink} to={text.to} size="small">
              すべて見る
            </Button>
          </Stack>
          <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
            Aurora-Link でつながっている {peersOnline} 台の鯖で公開されている{text.noun}です。
            {(k === 'game' || k === 'site') && '相手の鯖の人が作ったもので、この鯖とは別のサイトで動きます。'}
          </Typography>
          {body}
        </Box>
      );
    })
    .filter((b) => b !== null);

  if (blocks.length === 0) return null;
  return <>{blocks}</>;
};

export default AuroraHomeSection;
