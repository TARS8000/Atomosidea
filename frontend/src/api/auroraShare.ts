import { useEffect, useState } from 'react';
import axios from 'axios';
import { auroraApi } from './aurora';
import { teamApi } from './team';

/**
 * 「ほかの鯖（Aurora-Link）にも見せる」の印（aurora_share）。
 *
 * - 作品（動画・ゲーム・静的サイト・音楽）とチームに付ける。新しい作品は OFF が既定。
 * - 印を付けても、全体公開（チーム限定・リンク限定でない）のものだけがほかの鯖に見える。
 * - この鯖で Aurora-Link が動いていない（aurora-core がいない）ときは、どの画面にもチェックを出さない。
 */

export type AuroraShareKind = 'video' | 'game' | 'static-site' | 'music';

export const AURORA_SHARE_KINDS: AuroraShareKind[] = ['video', 'game', 'static-site', 'music'];

export const AURORA_SHARE_KIND_LABEL: Record<AuroraShareKind, string> = {
  video: '動画',
  game: 'ゲーム',
  'static-site': '静的サイト',
  music: '音楽',
};

/** チェックのラベルと補足（どの画面でも同じ言葉にする）。 */
export const AURORA_SHARE_LABEL = 'ほかの鯖（Aurora-Link）にも見せる';
export const AURORA_SHARE_HELP = 'Aurora-Link でつながっている鯖の人も見られるようになります。';

/** GET /api/my/aurora-share の 1 件。thumbnail_url は "" ならなし（そのまま <img src> に使えるパス）。 */
export interface AuroraShareItem {
  kind: AuroraShareKind;
  id: string;
  title: string;
  thumbnail_url: string;
  uploader_id: string;
  created_at: string;
  aurora_share: boolean;
}

const isKind = (v: unknown): v is AuroraShareKind => AURORA_SHARE_KINDS.includes(v as AuroraShareKind);

const toItem = (v: unknown): AuroraShareItem | null => {
  if (!v || typeof v !== 'object') return null;
  const o = v as Record<string, unknown>;
  if (!isKind(o.kind) || typeof o.id !== 'string' || !o.id) return null;
  const thumb = typeof o.thumbnail_url === 'string' ? o.thumbnail_url : '';
  return {
    kind: o.kind,
    id: o.id,
    title: typeof o.title === 'string' && o.title ? o.title : '(無題)',
    // この鯖のパスだけを画像に使う（念のため）
    thumbnail_url: thumb.startsWith('/') && !thumb.startsWith('//') ? thumb : '',
    uploader_id: o.uploader_id == null ? '' : String(o.uploader_id),
    created_at: typeof o.created_at === 'string' ? o.created_at : '',
    aurora_share: o.aurora_share === true,
  };
};

export const auroraShareApi = {
  /** 自分の公開作品（all=true は管理者だけ。この鯖の公開作品すべて。違えば 403）。 */
  list: async (all = false): Promise<AuroraShareItem[]> => {
    const res = await axios.get('/api/my/aurora-share', { params: all ? { all: 1 } : undefined });
    const items = res.data && Array.isArray(res.data.items) ? res.data.items : [];
    return items.map(toItem).filter((x: AuroraShareItem | null): x is AuroraShareItem => x !== null);
  },
  /** 作品の印を変える（投稿者本人か管理者）。 */
  set: async (kind: AuroraShareKind, id: string, auroraShare: boolean): Promise<boolean> => {
    const res = await axios.put('/api/my/aurora-share', { kind, id, aurora_share: auroraShare });
    return res.data && typeof res.data.aurora_share === 'boolean' ? res.data.aurora_share : auroraShare;
  },
  /** チームの印を変える（チームの owner/admin か、サイトの管理者）。 */
  setTeam: async (teamToken: string, auroraShare: boolean): Promise<void> => {
    await teamApi.update(teamToken, { aurora_share: auroraShare });
  },
};

/** 印を変えられなかったときの言葉。 */
export const auroraShareErrorText = (err: unknown): string => {
  if (axios.isAxiosError(err)) {
    const s = err.response?.status;
    if (s === 401) return 'ログインし直してからお試しください。';
    if (s === 403 || s === 404) return '変える権限がありません（作品は投稿者本人、チームは owner・admin、ほかは管理者だけが変えられます）。';
  }
  return '「ほかの鯖に見せる」を変えられませんでした。時間をおいてもう一度お試しください。';
};

// --- この鯖で Aurora-Link が動いているか ---

/**
 * GET /api/aurora/status（ログイン不要・軽い）で決める。aurora-core がいない（nginx が 502/503/504 を返す）と
 * auroraApi.status() は installed=false を返す。止めてある・孤立中（installed=true）でも印は前もって付けられるようにする。
 * 読めなかったとき（そのほかの誤り）は出さない側に倒す。1 ページで何度も呼ばないよう、結果をしばらく覚えておく。
 */
let installedCache: { at: number; promise: Promise<boolean> } | null = null;
const INSTALLED_CACHE_MS = 60_000;

export const fetchAuroraInstalled = (): Promise<boolean> => {
  const now = Date.now();
  if (installedCache && now - installedCache.at < INSTALLED_CACHE_MS) return installedCache.promise;
  const promise = auroraApi
    .status()
    .then((st) => st.installed)
    .catch((err) => {
      console.warn('[Aurora] Failed to load status for the share checkbox:', err);
      // 失敗は覚えない（次に開いたときにもう一度確かめる）
      installedCache = null;
      return false;
    });
  installedCache = { at: now, promise };
  return promise;
};

/** この鯖で Aurora-Link が動いているか。null は確かめている途中。 */
export const useAuroraInstalled = (): boolean | null => {
  const [installed, setInstalled] = useState<boolean | null>(null);
  useEffect(() => {
    let cancelled = false;
    fetchAuroraInstalled().then((v) => {
      if (!cancelled) setInstalled(v);
    });
    return () => {
      cancelled = true;
    };
  }, []);
  return installed;
};

/** 編集画面の「ほかの鯖に見せる」の枠に渡す値（詳細 API の応答から作る）。 */
export interface AuroraShareDetail {
  initial: boolean;
  /** 全体公開（チーム限定・リンク限定でない）か */
  selectable: boolean;
  disabledReason?: string;
}

/** 詳細 API の応答（team_id・is_private・aurora_share）から、枠に渡す値を作る。 */
export const auroraShareFromDetail = (data: unknown): AuroraShareDetail => {
  const o = (data && typeof data === 'object' ? data : {}) as Record<string, unknown>;
  const team = typeof o.team_id === 'string' && o.team_id !== '';
  const priv = o.is_private === true;
  return {
    initial: o.aurora_share === true,
    selectable: !team && !priv,
    disabledReason: team
      ? 'チーム限定の作品はほかの鯖に見せられません。'
      : priv
        ? 'リンク限定の作品はほかの鯖に見せられません。'
        : undefined,
  };
};
