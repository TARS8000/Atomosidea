/**
 * 作品ページ（動画・ゲーム・静的サイト・音楽）の OGP に使う作品の情報を、公開 API から読む。サーバー（Next.js）だけで使う。
 *
 * - 読む先は環境変数 OGP_API_ORIGIN（この鯖の nginx の OGP 用の口。例 http://frontend:8081）だけ。ほかへは依頼しない（SSRF にしない）。
 *   URL の ID は種類ごとの形（10 文字の英小文字・数字）を確かめ、encodeURIComponent してから入れる。リダイレクトはたどらない。
 * - 匿名で読む（Authorization も Cookie も付けない）。backend の詳細 API は匿名には
 *   status = 'public' のもの（チーム限定は can_view のとき）だけを返し、ほかは 404（ゲームのチーム限定は 403）。
 *   さらにここでは、status が 'public' のものだけを使う。チームの作品は、匿名で読めたとき（公開チーム）だけ OGP を出す
 *   （非公開チームの作品は匿名では 404 になるので、ここまで来ない。2026-12-17 にオーナーが「出す」と決めた）。
 * - 読めない・形が違う・遅い（1 秒）・大きすぎる（256 KiB）ときは null を返す（呼ぶ側はサイト全体の既定に任せる）。
 * - 同じ作品への依頼が続いても API を叩きすぎないよう、結果をメモリに覚える。はっきりした結果（公開の作品・200 だが公開でない・
 *   404・403）は 60 秒、一時的な失敗（429・5xx・時間切れ・つながらない）は 5 秒だけ。一時的な失敗を長く覚えると、
 *   本物の作品の OGP が長く消えたままになるため（OGP 用の口には nginx の回数制限をかけていない。量はここで抑える）。
 * - HTML は generateMetadata が終わるまで返らないので、API が遅い・止まっているときに Node の接続を握り続けないよう、
 *   読み込み中は同時に 8 本まで（超えたら読まずに null）、一時的な失敗が 5 回続いたら 15 秒は読まずに null にする。
 */

import type { Metadata } from 'next';
import { workMetadata, type WorkOgType } from './ogp';

export type WorkKind = 'video' | 'game' | 'staticSite' | 'music';

/** OGP に使う作品の情報（公開 API の応答から、確かめた項目だけを取り出したもの）。 */
export interface PublicWork {
  title: string;
  description: string;
  /** サムネイルのパス（/videos/thumbnails/...・/api/music/<ID>/cover/... など。無ければ null） */
  thumbnailPath: string | null;
}

/** 種類ごとの詳細 API のパスと、サムネイルの項目名・パスの形。 */
const KINDS: Record<
  WorkKind,
  { apiPath: string; pagePath: string; ogType: WorkOgType; thumbField: string; thumbPattern: RegExp }
> = {
  // video-worker の GET /api/videos/:id。サムネイルは thumbnail_path（/videos/thumbnails/<動画 ID>）
  video: {
    apiPath: '/api/videos/',
    pagePath: '/videos/',
    ogType: 'video.other',
    thumbField: 'thumbnail_path',
    thumbPattern: /^\/videos\/thumbnails\/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/,
  },
  // game-upload-api の GET /api/games/:id。サムネイルは thumbnail_url（/games/thumbnails/<ゲーム ID>）
  game: {
    apiPath: '/api/games/',
    pagePath: '/games/',
    ogType: 'website',
    thumbField: 'thumbnail_url',
    thumbPattern: /^\/games\/thumbnails\/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/,
  },
  // static-site-upload-api の GET /api/static-sites/:id。サムネイルは thumbnail_url（/static-sites/thumbnails/<名前>.<拡張子>）
  staticSite: {
    apiPath: '/api/static-sites/',
    pagePath: '/static-sites/',
    ogType: 'website',
    thumbField: 'thumbnail_url',
    thumbPattern: /^\/static-sites\/thumbnails\/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/,
  },
  // music-api の GET /api/music/:id。ジャケット画像は cover_path（/api/music/<曲 ID>/cover/<16 桁の 16 進>.jpg。無ければ ""）
  music: {
    apiPath: '/api/music/',
    pagePath: '/music/',
    ogType: 'music.song',
    thumbField: 'cover_path',
    thumbPattern: /^\/api\/music\/[a-z0-9]{10}\/cover\/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/,
  },
};

/**
 * 作品の ID の形。4 種類とも backend が crypto/rand の 5 バイトから作る 10 文字の 16 進（generateRandomID）。
 * nginx も動画の配信・ゲームの配信・静的サイトのサブドメイン・音楽の配信で [a-z0-9]{10} として扱うので、それに合わせる。
 */
const WORK_ID_PATTERN = /^[a-z0-9]{10}$/;

export const isValidWorkId = (id: unknown): id is string => typeof id === 'string' && WORK_ID_PATTERN.test(id);

const TIMEOUT_MS = 1000;
const MAX_BODY_BYTES = 256 * 1024;
const CACHE_TTL_MS = 60 * 1000;
const TRANSIENT_CACHE_TTL_MS = 5 * 1000;
const CACHE_MAX_ENTRIES = 500;
const MAX_IN_FLIGHT = 8;
const BREAKER_FAILURES = 5;
const BREAKER_OPEN_MS = 15 * 1000;

/** 読んだ結果。transient は一時的な失敗（あとで読み直せば変わりうる）。 */
interface LoadResult {
  work: PublicWork | null;
  transient: boolean;
}

const definite = (work: PublicWork | null): LoadResult => ({ work, transient: false });
const TRANSIENT: LoadResult = { work: null, transient: true };

/** OGP_API_ORIGIN（http/https のオリジンだけ。パスなどは捨てる）。無い・おかしいときは null（API を読まない）。 */
const apiOrigin = (): string | null => {
  const raw = process.env.OGP_API_ORIGIN;
  if (!raw) return null;
  try {
    const u = new URL(raw);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
    if (u.username || u.password) return null;
    return u.origin;
  } catch {
    return null;
  }
};

/** 応答の本文を上限つきで読む。上限を超えたら null。 */
const readLimited = async (res: Response): Promise<string | null> => {
  const declared = Number(res.headers.get('content-length'));
  if (Number.isFinite(declared) && declared > MAX_BODY_BYTES) {
    await res.body?.cancel().catch(() => undefined);
    return null;
  }
  if (!res.body) return null;
  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > MAX_BODY_BYTES) {
      await reader.cancel().catch(() => undefined);
      return null;
    }
    chunks.push(value);
  }
  const buf = new Uint8Array(total);
  let offset = 0;
  for (const c of chunks) {
    buf.set(c, offset);
    offset += c.byteLength;
  }
  // 壊れた UTF-8 は例外にする（中身を推測して出さない）
  return new TextDecoder('utf-8', { fatal: true }).decode(buf);
};

/** 応答の JSON から、公開の作品だけを取り出す。形が違えば null。 */
const toPublicWork = (kind: WorkKind, id: string, data: unknown): PublicWork | null => {
  if (typeof data !== 'object' || data === null || Array.isArray(data)) return null;
  const o = data as Record<string, unknown>;
  // 聞いた作品の応答か・公開か（チームの作品は、匿名で読めた＝公開チームのものだけがここへ来る）
  if (o.id !== id) return null;
  if (o.status !== 'public') return null;
  if (typeof o.title !== 'string') return null;
  const description = typeof o.description === 'string' ? o.description : '';
  const thumb = o[KINDS[kind].thumbField];
  const thumbnailPath =
    typeof thumb === 'string' && KINDS[kind].thumbPattern.test(thumb) && !thumb.includes('..') ? thumb : null;
  return { title: o.title, description, thumbnailPath };
};

const loadPublicWork = async (kind: WorkKind, id: string): Promise<LoadResult> => {
  const origin = apiOrigin();
  if (!origin) return definite(null);
  const url = new URL(KINDS[kind].apiPath + encodeURIComponent(id), origin);
  // 組み立てた URL が OGP_API_ORIGIN のまま・決めたパスのままかを念のため確かめる
  if (url.origin !== origin || url.pathname !== KINDS[kind].apiPath + id || url.search || url.hash) return definite(null);
  try {
    const res = await fetch(url, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      // 匿名で読む（Cookie・Authorization を付けない）。結果はこのファイルのメモリに覚える
      credentials: 'omit',
      cache: 'no-store',
      redirect: 'error',
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
    if (res.status !== 200) {
      await res.body?.cancel().catch(() => undefined);
      // 公開でない・無い（404・403 など 4xx）ははっきりした結果。429 と 5xx は一時的な失敗
      return res.status === 429 || res.status >= 500 ? TRANSIENT : definite(null);
    }
    const type = res.headers.get('content-type') ?? '';
    if (!/^application\/json(\s*;|$)/i.test(type)) {
      await res.body?.cancel().catch(() => undefined);
      return definite(null);
    }
    const text = await readLimited(res);
    if (text === null) return definite(null);
    return definite(toPublicWork(kind, id, JSON.parse(text)));
  } catch {
    // 時間切れ・つながらない・途中で切れた・JSON でない・UTF-8 でない など（区別せず一時的な失敗として短く覚える）
    return TRANSIENT;
  }
};

let inFlight = 0;
let consecutiveFailures = 0;
let breakerOpenUntil = 0;

/** 同時に読む本数と、失敗が続いたときの休みを守って読む。読まなかったときは一時的な失敗。 */
const guardedLoad = async (kind: WorkKind, id: string): Promise<LoadResult> => {
  if (Date.now() < breakerOpenUntil || inFlight >= MAX_IN_FLIGHT) return TRANSIENT;
  inFlight += 1;
  try {
    const result = await loadPublicWork(kind, id);
    if (result.transient) {
      consecutiveFailures += 1;
      if (consecutiveFailures >= BREAKER_FAILURES) {
        breakerOpenUntil = Date.now() + BREAKER_OPEN_MS;
        consecutiveFailures = 0;
      }
    } else {
      consecutiveFailures = 0;
    }
    return result;
  } finally {
    inFlight -= 1;
  }
};

interface CacheEntry {
  expires: number;
  value: Promise<PublicWork | null>;
}

/** 種類と ID ごとの結果（読み込み中のものも Promise のまま入れて、同時の依頼を 1 本にまとめる）。 */
const cache = new Map<string, CacheEntry>();

/**
 * 公開の作品の情報を返す。ID の形が違う・公開でない・読めないときは null。
 * 結果は 60 秒（一時的な失敗は 5 秒）覚える（null も覚える。存在しない ID を続けて送られても API を叩きすぎない）。
 */
export const fetchPublicWork = (kind: WorkKind, id: unknown): Promise<PublicWork | null> => {
  if (!isValidWorkId(id)) return Promise.resolve(null);
  const key = `${kind}:${id}`;
  const now = Date.now();
  const hit = cache.get(key);
  if (hit && hit.expires > now) return hit.value;
  if (hit) cache.delete(key);

  // 古いものから捨てて上限を守る（Map は入れた順に並ぶ）
  if (cache.size >= CACHE_MAX_ENTRIES) {
    for (const [k, v] of cache) {
      if (v.expires <= now) cache.delete(k);
    }
    while (cache.size >= CACHE_MAX_ENTRIES) {
      const oldest = cache.keys().next().value;
      if (oldest === undefined) break;
      cache.delete(oldest);
    }
  }
  const entry: CacheEntry = { expires: now + CACHE_TTL_MS, value: Promise.resolve(null) };
  entry.value = guardedLoad(kind, id).then((result) => {
    if (result.transient) entry.expires = Math.min(entry.expires, Date.now() + TRANSIENT_CACHE_TTL_MS);
    return result.work;
  });
  cache.set(key, entry);
  return entry.value;
};

/**
 * 作品ページの page.tsx の generateMetadata から呼ぶ。公開の作品なら作品の OGP を返し、
 * そうでなければ {}（layout のサイト全体の既定 siteMetadata のまま）を返す。
 */
export const workPageMetadata = async (kind: WorkKind, id: unknown): Promise<Metadata> => {
  if (!isValidWorkId(id)) return {};
  const work = await fetchPublicWork(kind, id);
  if (!work) return {};
  return workMetadata({
    title: work.title,
    description: work.description,
    thumbnailPath: work.thumbnailPath,
    path: KINDS[kind].pagePath + id,
    ogType: KINDS[kind].ogType,
  });
};
