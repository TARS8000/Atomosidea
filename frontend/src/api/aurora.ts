import axios, { AxiosHeaders } from 'axios';

// Aurora-Link（つながっている他の鯖の動画）の API。形は Docs/AuroraLink.md の 4.7・4.8。
// 管理者向け（/api/aurora/admin/...）だけは、共有の axios（AuthContext の interceptor が Authorization ヘッダーを付ける）を使う。
// 利用者向け（一覧・動画・サムネイル・HLS）は、ログインの情報（Authorization ヘッダー・Cookie）を送らない別の口（publicHttp）を使う
// （相手の鯖のデータを取り次ぐ口に、この鯖のトークンを流さない）。
//
// 相手の鯖から来た文字列（名前・題・説明・理由など）は、画面では文字としてだけ表示する（HTML にしない・リンクにしない）。
// 念のため、ここでも制御文字・書字方向の上書き文字を消し、長さを切ってから画面に渡す。
// URL は、形を確かめたノード ID・動画 ID からこのサイトの /api/aurora/... だけを組み立てる。
// ほかの鯖のゲーム・静的サイト（4.13）は、一覧・詳細・サムネイルだけをここで読む。中身（HTML・JavaScript）はこの鯖の画面からは
// 読まず、core が作った別のサイトの URL（isSafeAppUrl で確かめたもの）を sandbox の iframe・新しいタブで開くだけにする。

// --- 形の確認 ---

export const NODE_ID_RE = /^[a-z2-7]{32}$/;
export const VIDEO_ID_RE = /^[a-z0-9]{10}$/;
// 動画 ID の下の HLS のファイル（backend の protocol.HLSPathRe と同じ）
export const HLS_PATH_RE = /^(playlist\.m3u8|[0-9]{3,4}p\/(playlist\.m3u8|segment[0-9]{3,6}\.ts))$/;

export const isNodeId = (v: unknown): v is string => typeof v === 'string' && NODE_ID_RE.test(v);
export const isVideoId = (v: unknown): v is string => typeof v === 'string' && VIDEO_ID_RE.test(v);

// --- 音楽 ---

/** 曲の ID（Atomosidea の music.id。16 進の小文字 10 文字だが、動画と同じく英小文字・数字 10 文字まで受ける）。 */
export const MUSIC_ID_RE = /^[a-z0-9]{10}$/;
// 曲の ID の下の HLS のファイル（音質のディレクトリは "64k" のような <kbps>k。backend/music-service の profileDir と同じ）
export const MUSIC_HLS_PATH_RE = /^(playlist\.m3u8|[0-9]{2,4}k\/(playlist\.m3u8|segment[0-9]{3,6}\.ts))$/;
export const isMusicId = (v: unknown): v is string => typeof v === 'string' && MUSIC_ID_RE.test(v);

// --- ゲーム・静的サイト（アプリ。Docs/AuroraLink.md 4.13） ---

/** アプリの種類（protocol.AppGame・AppSite）。 */
export type AuroraAppKind = 'game' | 'site';
export const APP_ID_RE = /^[a-z0-9]{10}$/;
export const isAppId = (v: unknown): v is string => typeof v === 'string' && APP_ID_RE.test(v);
export const isAppKind = (v: unknown): v is AuroraAppKind => v === 'game' || v === 'site';
/** API のパスの種類（game → games、site → sites）。 */
export const appKindPath = (kind: AuroraAppKind): 'games' | 'sites' => (kind === 'game' ? 'games' : 'sites');

// --- チーム（Docs/AuroraLink.md 4.15） ---

/** 公開チームのトークン（URL の識別子。protocol の TeamToken と同じ形）。 */
export const TEAM_TOKEN_RE = /^[a-z0-9]{24}$/;
export const isTeamToken = (v: unknown): v is string => typeof v === 'string' && TEAM_TOKEN_RE.test(v);
/** チームの投稿の ID（UUID の小文字の形）。 */
export const TEAM_POST_ID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
export const isTeamPostId = (v: unknown): v is string => typeof v === 'string' && TEAM_POST_ID_RE.test(v);

// アプリのファイルのパスの 1 段（protocol.ParseAppPath と同じ。"." で始まる名前・空の段・%・\・空白・ASCII 以外は書けない）
const APP_SEGMENT_RE = /^[A-Za-z0-9_@+-][A-Za-z0-9._@+-]*$/;

/**
 * アプリの入口（entry）の形か（protocol.ValidAppEntry と同じ）：512 バイトまで・16 段まで・1 段 100 バイトまで、
 * 各段が決まった字だけで ".." を含まず "." で終わらない、最後の段の拡張子が html か htm（圧縮の印 .gz・.br は付かない）。
 */
export const isAppEntry = (v: unknown): v is string => {
  if (typeof v !== 'string' || v.length < 1 || v.length > 512) return false;
  const segs = v.split('/');
  if (segs.length > 16) return false;
  for (const seg of segs) {
    if (seg.length < 1 || seg.length > 100 || !APP_SEGMENT_RE.test(seg) || seg.includes('..') || seg.endsWith('.')) return false;
  }
  const last = segs[segs.length - 1];
  const dot = last.lastIndexOf('.');
  if (dot <= 0) return false;
  const ext = last.slice(dot + 1).toLowerCase();
  return ext === 'html' || ext === 'htm';
};

/** アプリのホストの先頭のラベル（<g|s>-<ID>-<ノード ID>。protocol.AppLabel と同じ）。形が違えば空。 */
export const appLabel = (kind: AuroraAppKind, node: string, id: string): string =>
  isAppKind(kind) && isNodeId(node) && isAppId(id) ? `${kind === 'game' ? 'g' : 's'}-${id}-${node}` : '';

// DNS のラベル 1 つ（小文字の英数字と "-"。先頭と末尾は "-" でない）
const DNS_LABEL_RE = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

// a と b が同じか、どちらかがもう一方の下か（core の dnsRelated と同じ）
const dnsRelated = (a: string, b: string): boolean => !!a && !!b && (a === b || a.endsWith(`.${b}`) || b.endsWith(`.${a}`));

/**
 * core が作ったアプリの URL（4.13.1・4.13.7）を、iframe・リンクに使ってよいか（Docs/AuroraLink.md 4.13.10）。
 * - 絶対 URL で、http: か https:、利用者名・パスワード・クエリ・"#" が無く、URL を読み直しても同じ文字列になる（正規の形）。
 * - ホストの先頭のラベルがちょうどこのアプリの <g|s>-<id>-<node>、残り（配信先のドメイン）は 2 つ以上の DNS のラベルで、
 *   最後のラベルに英字がある（IP アドレスは不可）。
 * - この鯖の画面と別のオリジンで、ホストがこの画面のホスト・この鯖の利用者のゲーム・静的サイトのドメインと同じでも、
 *   その下でも上でもない（同じサイトの名前に相手の HTML を出さない）。
 * - パスが "/" ＋ 入口（html・htm）。
 * 通らなければ、画面は iframe もリンクも出さない。
 */
export const isSafeAppUrl = (url: unknown, kind: AuroraAppKind, node: string, id: string): boolean => {
  const label = appLabel(kind, node, id);
  if (!label || typeof url !== 'string' || url.length > 1200 || /[\s\\]/.test(url)) return false;
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    return false;
  }
  if (u.protocol !== 'http:' && u.protocol !== 'https:') return false;
  if (u.username || u.password || u.search || u.hash) return false;
  // 読み直しても同じ文字列（"/a/../b"・大文字・既定のポートの書き方などで別の URL にならない）
  if (url !== `${u.origin}${u.pathname}`) return false;
  const host = u.hostname;
  if (!host.startsWith(`${label}.`)) return false;
  const suffix = host.slice(label.length + 1);
  const labels = suffix.split('.');
  if (labels.length < 2 || suffix.length > 200 || !labels.every((l) => DNS_LABEL_RE.test(l))) return false;
  if (!/[a-z]/.test(labels[labels.length - 1])) return false;
  // この鯖の画面・利用者のゲーム・静的サイトのドメインとは別のサイトにする
  if (u.origin === window.location.origin) return false;
  const here = window.location.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  if (dnsRelated(host, here) || dnsRelated(suffix, here)) return false;
  const staticDomain = String(process.env.NEXT_PUBLIC_STATIC_SITE_DOMAIN || '').toLowerCase();
  if (staticDomain && dnsRelated(suffix, staticDomain)) return false;
  return isAppEntry(u.pathname.slice(1));
};

// --- ログインの情報を送らない口（利用者向け） ---

// 利用者向けの API のパス（/api/aurora/ の下で、admin でないもの）
const isPublicAuroraPath = (url: string): boolean => {
  try {
    const u = new URL(url, window.location.origin);
    return (
      u.origin === window.location.origin &&
      u.pathname.startsWith('/api/aurora/') &&
      !u.pathname.startsWith('/api/aurora/admin') &&
      !u.pathname.includes('..')
    );
  } catch {
    return false;
  }
};

/**
 * 利用者向けの /api/aurora/... を読む axios。共有の axios とは別のもので、AuthContext の interceptor は掛からない。
 * fetch で credentials: 'omit'（withCredentials: false）にするので、同じオリジンでも Cookie を送らない。
 * 念のため、送る直前に Authorization ヘッダーを消し、/api/aurora/admin などほかのパスには送らない。
 */
const publicHttp = axios.create({
  adapter: 'fetch',
  withCredentials: false,
});
publicHttp.interceptors.request.use((config) => {
  const url = axios.getUri(config);
  if (!isPublicAuroraPath(url)) throw new Error('aurora: refused path');
  const headers = AxiosHeaders.from(config.headers);
  headers.delete('Authorization');
  headers.delete('Cookie');
  config.headers = headers;
  config.withCredentials = false;
  return config;
});

// 上限（backend の protocol と同じ値）
export const MAX_NAME_LEN = 64;
export const MAX_TITLE_LEN = 200;
export const MAX_DESC_LEN = 5000;
export const MAX_QUERY_LEN = 100;
export const MAX_REASON_LEN = 200;
export const MAX_INVITE_LEN = 4096;
export const INVITE_PREFIX = 'aurora1.';

// 画面に出す文言（API が使えないとき）
export const NOT_IN_USE_TEXT = 'Aurora-Link はこの鯖では使われていません。';

// 消す文字：制御文字（改行・タブは別に扱う）、ゼロ幅スペース、書字方向の制御文字、BOM、
// 見えない文字（ソフトハイフン・ワードジョイナーなど・行間注記・タグ文字。見えない文字で名前を別の鯖に似せる・文を隠す、を防ぐ）
// eslint-disable-next-line no-control-regex
const STRIP_RE = /[\u0000-\u0008\u000B-\u001F\u007F-\u009F\u00AD\u180E\u200B\u200E\u200F\u202A-\u202E\u2060-\u2064\u2066-\u206F\u061C\uFEFF\uFFF9-\uFFFB\u{E0000}-\u{E007F}]/gu;

/** 相手から来た文字列を表示用に整える（文字列でなければ空）。maxLen は文字数（コードポイント）。 */
export const cleanText = (v: unknown, maxLen: number, keepNewlines = false): string => {
  if (typeof v !== 'string') return '';
  // 行区切り・段落区切り（U+2028・U+2029）は改行として扱う
  let s = v.replace(/\r/g, '').replace(/[\u2028\u2029]/g, '\n').replace(STRIP_RE, '');
  if (!keepNewlines) s = s.replace(/[\n\t]/g, ' ');
  const chars = Array.from(s);
  if (chars.length > maxLen) s = chars.slice(0, maxLen).join('');
  return s.trim();
};

/** ノード ID を 4 文字ずつ "-" で区切る（identity.FormatNodeID と同じ）。 */
export const formatNodeId = (id: string): string => (id.match(/.{1,4}/g) ?? []).join('-');

/** ノード ID の頭 8 文字（"abcd-efgh"）。名前が無い・ぶつかるときの目印。 */
export const shortNodeId = (id: string): string => formatNodeId(id).slice(0, 9);

/**
 * 相手の鯖の表示名を決める（node_id → 表示名）。名前は相手が招待コードに書いたものなので、
 * ほかの鯖と同じ名前（大文字小文字・全角半角の違いだけのものを含む）や reserved（「この鯖」など）と同じ名前のときは、
 * ノード ID の頭を添えて、別の鯖になりすませないようにする。
 */
export const peerDisplayNames = (
  peers: { node_id: string; name: string }[],
  reserved: string[] = [],
): Map<string, string> => {
  const key = (s: string) => s.normalize('NFKC').toLowerCase().replace(/\s+/g, ' ').trim();
  const count = new Map<string, number>();
  for (const r of reserved) count.set(key(r), 2);
  for (const p of peers) {
    const k = key(p.name);
    if (k) count.set(k, (count.get(k) ?? 0) + 1);
  }
  const out = new Map<string, string>();
  for (const p of peers) {
    const k = key(p.name);
    if (!k) out.set(p.node_id, shortNodeId(p.node_id));
    else if ((count.get(k) ?? 0) > 1) out.set(p.node_id, `${p.name}（${shortNodeId(p.node_id)}）`);
    else out.set(p.node_id, p.name);
  }
  return out;
};

/** ノード ID を 4 文字ずつの組に分ける（読み上げて確かめる画面用）。 */
export const nodeIdGroups = (id: string): string[] => id.match(/.{1,4}/g) ?? [];

const num = (v: unknown, def = 0): number => (typeof v === 'number' && Number.isFinite(v) ? v : def);
const bool = (v: unknown): boolean => v === true;
const isObject = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v);
const obj = (v: unknown): Record<string, unknown> => (isObject(v) ? v : {});
const list = (v: unknown, max: number): unknown[] => (Array.isArray(v) ? v.slice(0, max) : []);
const strings = (v: unknown, max: number, maxLen: number): string[] =>
  list(v, max).map((s) => cleanText(s, maxLen)).filter((s) => s !== '');

// --- 誤りの扱い ---

/** 応答が JSON のオブジェクトでなかった（nginx に /api/aurora/ の行き先が無く index.html が返った、など）。 */
export class AuroraUnavailableError extends Error {
  constructor() {
    super('aurora unavailable');
    this.name = 'AuroraUnavailableError';
  }
}

const ensureObject = (data: unknown): Record<string, unknown> => {
  if (!isObject(data)) throw new AuroraUnavailableError();
  return data;
};

/** サーバーが返した {"error": "..."} の中身（無ければ空）。 */
export const serverErrorCode = (err: unknown): string => {
  if (!axios.isAxiosError(err)) return '';
  const data = err.response?.data;
  return isObject(data) ? cleanText(data.error, 200) : '';
};

/**
 * aurora-core がこの鯖にいない（使われていない）とみなせる誤りか。
 * nginx は aurora-core の名前を引けないと 502 を返す（本文は nginx の HTML で、{"error"} が無い）。
 */
export const isCoreMissing = (err: unknown): boolean => {
  if (err instanceof AuroraUnavailableError) return true;
  if (!axios.isAxiosError(err) || !err.response) return false;
  const s = err.response.status;
  return (s === 502 || s === 503 || s === 504) && serverErrorCode(err) === '';
};

export const errorStatus = (err: unknown): number => (axios.isAxiosError(err) ? err.response?.status ?? 0 : 0);

// edge・core の英語の短い理由を日本語にする（上から順に調べる）。
// 理由の中には相手が決めた文字（招待コードの名前など）が入ることがあるので、決まった言い回しは先頭から（^）合わせ、
// 名前の中の言葉で別の文に化けないようにする。知らないものは、ステータスごとの文に元の理由を添える。
type ErrorText = string | ((code: string) => string);

const INVITE_REMAKE = '相手に招待コードを作り直してもらってください。';

const PUBLIC_REFUSED: Record<string, string> = {
  full: '相手の鯖の自動の相手の枠がいっぱいなので、断られました。しばらくしてからお試しください。',
  refused:
    '相手の鯖に断られました（相手のブロックの一覧にこの鯖が入っている・相手の鯖でこの鯖が隔離中か止められている、など）。相手の管理者に確かめてください。',
  invalid: '相手の鯖が、この鯖の公開カードを正しくないとして断りました（この鯖か相手の鯖の時計が大きくずれている、など）。',
  busy: '相手の鯖の扉が混み合っています。少し待ってからお試しください。',
};

const ERROR_TEXTS: [RegExp, ErrorText][] = [
  // --- 自動公開モード（4.14。「peer refused: <理由>」の理由は相手の鯖が返したものなので、下のあいまいな言い回しより先に見る） ---
  [/^peer refused: ?(full|refused|invalid|busy)$/i, (code) => PUBLIC_REFUSED[code.replace(/^peer refused: ?/i, '').toLowerCase()]],
  [/^peer refused:/i, '相手の鯖に断られました。'],
  [
    /^no answer\b/i,
    '相手の鯖から答えがありませんでした。相手が自動公開モードでない・TCP で待ち受けていない・アドレスかポートが違う、などが考えられます。',
  ],
  [/^public mode is off$/i, '自動公開モードが OFF です。設定で ON にしてからお試しください。'],
  [
    /^too many public peers$/i,
    '自動の相手の数が上限（32）に達しています。使っていない自動の相手を削除するか、しばらく待ってください（一度もつながらない自動の相手は 10 分ほどで消えます）。',
  ],
  [
    /^invalid endpoint$/i,
    'アドレスの形が正しくないか、使えないアドレスです（tcp://ホスト:ポート の形にしてください。ループバック・リンクローカルなどは使えません）。',
  ],
  [/^invalid card$/i, '相手の鯖の公開カードが正しくありませんでした（署名・期限の誤り、またはこの鯖自身につないだ、など）。'],
  [/^origin can only be set to invite$/i, '自動の相手を、招待の相手に変えることだけができます。'],

  // --- 招待コードの取り込み・下見（相手の名前が入りうるものを先に） ---
  [
    /^tunnel address collides with peer .*has never connected/i,
    (code) => {
      const id = /\(([a-z2-7]{4}(?:-[a-z2-7]{4}){7})\)/.exec(code)?.[1];
      return (
        `トンネルのアドレスが、まだ一度もつながっていない登録済みの相手${id ? `（ノード ID ${id}）` : ''}とぶつかりました。` +
        'その相手がなりすまし（他人の鍵を載せた招待コード）なら、相手の表で削除してから、この招待コードを追加し直してください。'
      );
    },
  ],
  [/^tunnel address collides/i, `トンネルのアドレスがほかの鯖（またはこの鯖）とぶつかりました。${INVITE_REMAKE}`],
  [
    /^invite endpoint .* is not allowed/i,
    `招待コードの接続先に、使えないアドレス（ループバック・未指定・マルチキャスト・リンクローカル）が入っています。相手に、外から届くアドレスで招待コードを作り直してもらってください。`,
  ],
  [/^invalid invite endpoint$/i, `招待コードの接続先の形が正しくありません。${INVITE_REMAKE}`],
  [
    /^node id differs from the confirmed one$/i,
    '招待コードのノード ID が、確かめたものと違います。招待コードがすり替えられたおそれがあります。貼り直して、ノード ID を確かめ直してください。',
  ],
  [/^this is our own invite$|own invite/i, 'この鯖自身の招待コードは追加できません。'],
  [/^peer already registered$/i, 'この相手はもう登録されています。'],
  [/^too many peers$/i, '相手の数が上限に達しています。使っていない相手を削除してください。'],
  [/^invite expired$|^expired$/i, `招待コードの期限が切れています。${INVITE_REMAKE}`],
  [
    /^invalid invite$/i,
    `招待コードが正しくありません（署名が合わない・期限切れ・鍵が弱い・同じ項目が重なっている・途中で書き換わった、など）。${INVITE_REMAKE}`,
  ],
  [/weak/i, `招待コードの鍵が弱い（使ってはいけない値の）鍵です。${INVITE_REMAKE}`],
  [
    /duplicate|case.?variant|casefold/i,
    '送った内容に、同じ名前の項目が重なっています（大文字・小文字の違いだけのものを含む）。ページを読み込み直してからお試しください。',
  ],
  [/^ttl_hours must be/i, '有効期限は 1〜720 時間にしてください。'],
  [/^invite failed$/i, '招待コードを作れませんでした。aurora-edge のログを確かめてください。'],

  // --- 孤立 ---
  [/^not isolated$/i, 'この鯖は孤立していません。'],
  [/^isolated$/i, 'この鯖は孤立中なので、相手とやり取りできません。'],
  [/^disabled$/i, 'Aurora-Link は止まっています。'],
  [/^unavailable$/i, 'いまは使えません（Aurora-Link が止まっているか、この鯖が孤立中です）。'],
  [/^too many wrong codes|try again later|locked/i, '間違いが続いたので、しばらく受け付けません。10 分ほど待ってからお試しください。'],
  [/^wrong code$/i, '解除コードが違います。'],

  // --- 設定・相手の変更 ---
  [/^(node_)?name must not be empty$/i, '名前を入れてください。'],
  [/^alert_policy must be/i, '知らせの方針の値が正しくありません。'],
  [/^alert_threshold must be/i, '知らせのしきい値は 1〜10 にしてください。'],
  [/^quarantine_threshold must be/i, '隔離する点数は 10〜10000 にしてください。'],
  [/^(invalid change|invalid settings|invalid peer|bad node id|bad path|bad limit|bad since|bad query)$/i, '入力が正しくありません。'],

  // --- 送った本文の形（core・edge） ---
  [/^(bad_body|body_must_be_json_object|bad json|trailing data|empty body)$/i, '送った内容の形が正しくありません。ページを読み込み直してからお試しください。'],
  [/^(body_too_large|body too large or unreadable)$/i, '送る内容が大きすぎます。'],

  // --- 回数・混み具合 ---
  [/^rate_limited$/i, '短いあいだに頼みすぎたので、少しのあいだ受け付けません。少し待ってからお試しください。'],
  [/^rate limited by peer$/i, '相手の鯖が混み合っています。少し待ってからお試しください。'],
  [/^busy$/i, 'いま混み合っています。少し待ってからお試しください。'],

  // --- core と edge ---
  [/^auth_unavailable$/i, 'ログインを確かめられませんでした。少し待ってからお試しください。'],
  [/^edge_unavailable$/i, 'aurora-edge に届きません。コンテナが動いているか確かめてください。'],
  [/^edge_error$|failed$/i, 'aurora-edge で処理に失敗しました。edge のログを確かめてください。'],
  [/^unauthorized$/i, 'ログインし直してください。'],
  [/^apps not shared$/i, '相手の鯖がゲーム・静的サイトを見せていません。'],
  [/^teams not shared$/i, '相手の鯖がチームを見せていません。'],
  [/^app too large$/i, 'このゲーム・静的サイトは大きすぎるので、この鯖では開けません。'],
  [/^(forbidden by peer|not shared|peer not available)$/i, '相手の鯖が見せていません。'],
  [/^forbidden$/i, 'この操作は管理者だけができます。'],
  [/^peer unreachable$/i, '相手の鯖に届きませんでした。'],
  [/^(bad_response|bad_gateway|too_large|bad response from peer|peer error)$/i, '相手の鯖の応答が正しくありませんでした。'],
  [/^timeout$/i, '時間内に応答がありませんでした。'],
  [/^canceled$/i, '処理が取り消されました。もう一度お試しください。'],
  [/^query too long$/i, '検索語が長すぎます。'],
  [/^(unknown peer|peer not found|not_found|not found)$/i, '見つかりません。'],
];

/**
 * サーバーの短い理由（英語）を日本語にする。知らないものは null。
 * 理由には相手が決めた文字が入りうるので、そのまま文として出さない（呼ぶ側で、決まった文に添えるだけにする）。
 */
export const auroraCodeText = (code: string): string | null => {
  const c = cleanText(code, 300);
  if (!c) return null;
  const hit = ERROR_TEXTS.find(([re]) => re.test(c));
  if (!hit) return null;
  return typeof hit[1] === 'function' ? hit[1](c) : hit[1];
};

const STATUS_TEXTS: Record<number, string> = {
  400: '入力が正しくありません。',
  401: 'ログインし直してください。',
  403: 'この操作は管理者だけができます。',
  404: '見つかりません。',
  409: 'ほかの変更とぶつかりました。読み込み直してからお試しください。',
  413: '送る内容が大きすぎます。',
  429: 'アクセスが集中しています。少し待ってからお試しください。',
  502: '相手の鯖に届かないか、相手の応答が正しくありませんでした。',
  503: 'いまは使えません（この鯖が孤立中など）。',
  504: '時間内に応答がありませんでした。',
};

/**
 * 誤りを画面に出す文にする。overrides で、その操作に合う文をステータスごとに指定できる
 * （例：解除コードの 403 は「解除コードが違います」）。
 */
export const auroraErrorText = (
  err: unknown,
  fallback = '処理に失敗しました。',
  overrides: Record<number, string> = {},
): string => {
  if (isCoreMissing(err)) return NOT_IN_USE_TEXT;
  if (!axios.isAxiosError(err)) return fallback;
  if (!err.response) {
    return err.code === 'ECONNABORTED' || err.code === 'ETIMEDOUT'
      ? '時間内に応答がありませんでした。'
      : 'サーバーに届きませんでした。通信を確かめてください。';
  }
  const status = err.response.status;
  if (overrides[status]) return overrides[status];
  const code = serverErrorCode(err);
  if (code) {
    const known = auroraCodeText(code);
    if (known) return known;
    // 日本語の文（nginx の 429 など。英語の決まった言い回しに当たらなかったもの）はそのまま出す
    if (/[^\x20-\x7e]/.test(code)) return code;
    // 知らない理由は、ステータスごとの文に短く添える
    return `${STATUS_TEXTS[status] ?? fallback}（${Array.from(code).slice(0, 120).join('')}）`;
  }
  return STATUS_TEXTS[status] ?? fallback;
};

// --- 利用者向け（ログインは要らない） ---

/**
 * GET /api/aurora/status。installed=false は「この鯖では使われていない（aurora-core がいない）」、
 * installed=true で available=false は「aurora-core はいるが aurora-edge に届かない」。
 */
export interface AuroraPublicStatus {
  installed: boolean;
  available: boolean;
  enabled: boolean;
  isolated: boolean;
  name: string;
  peers_online: number;
  /**
   * ほかの鯖のゲーム・静的サイト（4.13.7）。configured は AURORA_APPS_ORIGIN があるか、enabled はこの鯖の利用者が今見られるか
   * （configured・全体が有効・孤立していない・「ほかの鯖のゲーム・静的サイトを見られるようにする」）、peers_online は見られる鯖の数。
   */
  apps: { configured: boolean; enabled: boolean; peers_online: number };
  /**
   * ほかの鯖の公開チーム（4.15.5）。enabled はこの鯖の利用者が今見られるか（全体が有効・孤立していない・「チームを見る」）、
   * peers_online は見られる鯖の数。
   */
  teams: { enabled: boolean; peers_online: number };
  /**
   * ほかの鯖の音楽。enabled はこの鯖の利用者が今聴けるか、peers_online は聴ける鯖の数。
   * core が music を返さないときは動画と同じ条件とみなす（音楽は動画と同じ「見る」の扱い）。
   */
  music: { enabled: boolean; peers_online: number };
}

/** GET /api/aurora/peers の 1 件。videos・apps・teams・music は、その鯖の動画・ゲームと静的サイト・チーム・音楽を見てよいか。 */
export interface AuroraPeerSummary {
  node_id: string;
  name: string;
  online: boolean;
  videos: boolean;
  apps: boolean;
  teams: boolean;
  music: boolean;
}

/**
 * 相手の鯖のゲーム・静的サイト（protocol.App ＋ どの鯖のものか ＋ 開く URL）。
 * url は core が作ったもので、isSafeAppUrl が通ったものだけを入れる（通らなければ空。画面は開かせない）。
 * width・height（0 は分からない）・scale・offset_x・offset_y はゲームの表示の大きさと位置（サイトでは 0・1・0・0）。
 */
export interface AuroraApp {
  kind: AuroraAppKind;
  id: string;
  node_id: string;
  node_name: string;
  title: string;
  description: string;
  created_at: string;
  has_thumbnail: boolean;
  entry: string;
  url: string;
  width: number;
  height: number;
  scale: number;
  offset_x: number;
  offset_y: number;
}

export interface AuroraAppList {
  apps: AuroraApp[];
  errors: AuroraPeerError[];
}

/** 相手の鯖の公開チーム（protocol.Team ＋ どの鯖のものか。4.15）。member_count の 0 は「分からない」を含む。 */
export interface AuroraTeam {
  token: string;
  node_id: string;
  node_name: string;
  name: string;
  description: string;
  created_at: string;
  member_count: number;
}

export interface AuroraTeamList {
  teams: AuroraTeam[];
  errors: AuroraPeerError[];
}

/** 公開チームの投稿（protocol.TeamPost）。body は文字としてだけ出す（HTML にしない・リンクにしない）。 */
export interface AuroraTeamPost {
  id: string;
  title: string;
  body: string;
  author_name: string;
  created_at: string;
}

/** 相手の鯖の動画（protocol.Video ＋ どの鯖のものか）。 */
export interface AuroraVideo {
  id: string;
  node_id: string;
  node_name: string;
  title: string;
  description: string;
  created_at: string;
  has_thumbnail: boolean;
}

/** 一覧で読み込めなかった鯖。 */
export interface AuroraPeerError {
  node_id: string;
  error: string;
}

export interface AuroraVideoList {
  videos: AuroraVideo[];
  errors: AuroraPeerError[];
}

/** 相手の鯖の曲（protocol の Music ＋ どの鯖のものか）。duration_seconds の 0 は「分からない」。 */
export interface AuroraMusic {
  id: string;
  node_id: string;
  node_name: string;
  title: string;
  artist: string;
  description: string;
  created_at: string;
  duration_seconds: number;
  has_cover: boolean;
}

export interface AuroraMusicList {
  music: AuroraMusic[];
  errors: AuroraPeerError[];
}

const UNAVAILABLE: AuroraPublicStatus = {
  installed: false,
  available: false,
  enabled: false,
  isolated: false,
  name: '',
  peers_online: 0,
  apps: { configured: false, enabled: false, peers_online: 0 },
  teams: { enabled: false, peers_online: 0 },
  music: { enabled: false, peers_online: 0 },
};

const toVideo = (v: unknown, fallbackNode?: string): AuroraVideo | null => {
  const o = obj(v);
  if (!isVideoId(o.id)) return null;
  const node = isNodeId(o.node_id) ? o.node_id : fallbackNode;
  if (!isNodeId(node)) return null;
  return {
    id: o.id,
    node_id: node,
    node_name: cleanText(o.node_name, MAX_NAME_LEN),
    title: cleanText(o.title, MAX_TITLE_LEN) || '(無題)',
    description: cleanText(o.description, MAX_DESC_LEN, true),
    created_at: cleanText(o.created_at, 64),
    has_thumbnail: bool(o.has_thumbnail),
  };
};

const toVideoList = (data: unknown, fallbackNode?: string): AuroraVideoList => {
  const o = ensureObject(data);
  const seen = new Set<string>();
  const videos: AuroraVideo[] = [];
  for (const item of list(o.videos, 2000)) {
    const v = toVideo(item, fallbackNode);
    if (!v || seen.has(`${v.node_id}/${v.id}`)) continue;
    seen.add(`${v.node_id}/${v.id}`);
    videos.push(v);
  }
  const errors = list(o.errors, 100)
    .map((e) => obj(e))
    .filter((e) => isNodeId(e.node_id))
    .map((e) => ({ node_id: e.node_id as string, error: cleanText(e.error, 200) }));
  return { videos, errors };
};

// 曲の長さの上限（秒。24 時間。これより長い値は「分からない」とする）
const MAX_MUSIC_SECONDS = 24 * 60 * 60;
export const MAX_ARTIST_LEN = 200;

const toMusic = (v: unknown, fallbackNode?: string): AuroraMusic | null => {
  const o = obj(v);
  if (!isMusicId(o.id)) return null;
  const node = isNodeId(o.node_id) ? o.node_id : fallbackNode;
  if (!isNodeId(node)) return null;
  const d = num(o.duration_seconds);
  return {
    id: o.id,
    node_id: node,
    node_name: cleanText(o.node_name, MAX_NAME_LEN),
    title: cleanText(o.title, MAX_TITLE_LEN) || '(無題)',
    artist: cleanText(o.artist, MAX_ARTIST_LEN),
    description: cleanText(o.description, MAX_DESC_LEN, true),
    created_at: cleanText(o.created_at, 64),
    duration_seconds: d > 0 && d <= MAX_MUSIC_SECONDS ? d : 0,
    has_cover: bool(o.has_cover),
  };
};

const toMusicList = (data: unknown, fallbackNode?: string): AuroraMusicList => {
  const o = ensureObject(data);
  const seen = new Set<string>();
  const music: AuroraMusic[] = [];
  for (const item of list(o.music, 2000)) {
    const m = toMusic(item, fallbackNode);
    if (!m || seen.has(`${m.node_id}/${m.id}`)) continue;
    seen.add(`${m.node_id}/${m.id}`);
    music.push(m);
  }
  const errors = list(o.errors, 100)
    .map((e) => obj(e))
    .filter((e) => isNodeId(e.node_id))
    .map((e) => ({ node_id: e.node_id as string, error: cleanText(e.error, 200) }));
  return { music, errors };
};

// 数を範囲に収める（範囲の外・数でないものは def。clamp なら端に寄せる）
const inRange = (v: unknown, min: number, max: number, def: number, clamp = false): number => {
  if (typeof v !== 'number' || !Number.isFinite(v)) return def;
  if (v >= min && v <= max) return v;
  return clamp ? Math.min(max, Math.max(min, v)) : def;
};

const toApp = (v: unknown, kind: AuroraAppKind, fallbackNode?: string): AuroraApp | null => {
  const o = obj(v);
  // 種類は頼んだものと同じ、ID・入口は決まった形（違えば捨てる）
  if (!isAppId(o.id) || o.kind !== kind || !isAppEntry(o.entry)) return null;
  const node = isNodeId(o.node_id) ? o.node_id : fallbackNode;
  if (!isNodeId(node)) return null;
  const game = kind === 'game';
  return {
    kind,
    id: o.id,
    node_id: node,
    node_name: cleanText(o.node_name, MAX_NAME_LEN),
    title: cleanText(o.title, MAX_TITLE_LEN) || '(無題)',
    description: cleanText(o.description, MAX_DESC_LEN, true),
    created_at: cleanText(o.created_at, 64),
    has_thumbnail: bool(o.has_thumbnail),
    entry: o.entry,
    url: typeof o.url === 'string' && isSafeAppUrl(o.url, kind, node, o.id) ? o.url : '',
    width: game ? Math.floor(inRange(o.width, 1, 8192, 0)) : 0,
    height: game ? Math.floor(inRange(o.height, 1, 8192, 0)) : 0,
    scale: game ? inRange(o.scale, 0.1, 10, 1) : 1,
    offset_x: game ? inRange(o.offset_x, -4096, 4096, 0, true) : 0,
    offset_y: game ? inRange(o.offset_y, -4096, 4096, 0, true) : 0,
  };
};

const toAppList = (data: unknown, kind: AuroraAppKind, fallbackNode?: string): AuroraAppList => {
  const o = ensureObject(data);
  const seen = new Set<string>();
  const apps: AuroraApp[] = [];
  for (const item of list(o.apps, 2000)) {
    const a = toApp(item, kind, fallbackNode);
    if (!a || seen.has(`${a.node_id}/${a.id}`)) continue;
    seen.add(`${a.node_id}/${a.id}`);
    apps.push(a);
  }
  const errors = list(o.errors, 100)
    .map((e) => obj(e))
    .filter((e) => isNodeId(e.node_id))
    .map((e) => ({ node_id: e.node_id as string, error: cleanText(e.error, 200) }));
  return { apps, errors };
};

// チームの上限（protocol/teams.go と同じ値）
export const MAX_TEAM_NAME_LEN = 255;
export const MAX_TEAM_DESC_LEN = 5000;
export const MAX_TEAM_POST_TITLE_LEN = 255;
export const MAX_TEAM_POST_BODY_LEN = 10000;
export const MAX_TEAM_MEMBERS = 1000000;
const MAX_TEAM_POSTS = 50;

const toTeam = (v: unknown, fallbackNode?: string): AuroraTeam | null => {
  const o = obj(v);
  if (!isTeamToken(o.token)) return null;
  const node = isNodeId(o.node_id) ? o.node_id : fallbackNode;
  if (!isNodeId(node)) return null;
  return {
    token: o.token,
    node_id: node,
    node_name: cleanText(o.node_name, MAX_NAME_LEN),
    name: cleanText(o.name, MAX_TEAM_NAME_LEN) || '(無題)',
    description: cleanText(o.description, MAX_TEAM_DESC_LEN, true),
    created_at: cleanText(o.created_at, 64),
    member_count: Math.floor(inRange(o.member_count, 0, MAX_TEAM_MEMBERS, 0)),
  };
};

const toTeamList = (data: unknown, fallbackNode?: string): AuroraTeamList => {
  const o = ensureObject(data);
  const seen = new Set<string>();
  const teams: AuroraTeam[] = [];
  for (const item of list(o.teams, 2000)) {
    const t = toTeam(item, fallbackNode);
    if (!t || seen.has(`${t.node_id}/${t.token}`)) continue;
    seen.add(`${t.node_id}/${t.token}`);
    teams.push(t);
  }
  const errors = list(o.errors, 100)
    .map((e) => obj(e))
    .filter((e) => isNodeId(e.node_id))
    .map((e) => ({ node_id: e.node_id as string, error: cleanText(e.error, 200) }));
  return { teams, errors };
};

const toTeamPost = (v: unknown): AuroraTeamPost | null => {
  const o = obj(v);
  if (!isTeamPostId(o.id)) return null;
  return {
    id: o.id,
    title: cleanText(o.title, MAX_TEAM_POST_TITLE_LEN) || '(無題)',
    body: cleanText(o.body, MAX_TEAM_POST_BODY_LEN, true),
    author_name: cleanText(o.author_name, MAX_NAME_LEN),
    created_at: cleanText(o.created_at, 64),
  };
};

const toTeamPosts = (data: unknown): AuroraTeamPost[] => {
  const o = ensureObject(data);
  const seen = new Set<string>();
  const posts: AuroraTeamPost[] = [];
  for (const item of list(o.posts, MAX_TEAM_POSTS * 2)) {
    const p = toTeamPost(item);
    if (!p || seen.has(p.id)) continue;
    seen.add(p.id);
    posts.push(p);
    if (posts.length >= MAX_TEAM_POSTS) break;
  }
  return posts;
};

/** 相手のチームの API の基点（形が違えば null）。 */
export const auroraTeamPath = (node: string, token: string): string | null =>
  isNodeId(node) && isTeamToken(token) ? `/api/aurora/peers/${node}/teams/${token}` : null;

/** チームの誤りの文（4.15.6）。 */
export const auroraTeamErrorText = (err: unknown): string =>
  auroraErrorText(err, 'チームを読み込めませんでした。', {
    403: 'この鯖のチームは今は見られません。',
    404: 'そのチームは見つからないか、今は見られません。',
  });

/** 相手のアプリの API の基点（形が違えば null）。 */
export const auroraAppPath = (kind: AuroraAppKind, node: string, id: string): string | null =>
  isAppKind(kind) && isNodeId(node) && isAppId(id) ? `/api/aurora/peers/${node}/${appKindPath(kind)}/${id}` : null;

/** アプリの誤りの文（4.13.10）。 */
export const auroraAppErrorText = (err: unknown, kind: AuroraAppKind): string =>
  auroraErrorText(err, kind === 'game' ? 'ゲームを読み込めませんでした。' : '静的サイトを読み込めませんでした。', {
    403: 'この鯖のゲーム・静的サイトは今は見られません。',
    404: kind === 'game' ? 'そのゲームは見つからないか、今は遊べません。' : 'その静的サイトは見つからないか、今は見られません。',
  });

// 検索語を整える（空なら送らない）
const queryParams = (q: string): Record<string, string> | undefined => {
  const s = cleanText(q, MAX_QUERY_LEN);
  return s ? { q: s } : undefined;
};

const needNode = (node: string): string => {
  if (!isNodeId(node)) throw new Error('bad node id');
  return node;
};

/** 相手の動画の API の基点（ID の形が違えば null）。 */
export const auroraVideoPath = (node: string, id: string): string | null =>
  isNodeId(node) && isVideoId(id) ? `/api/aurora/peers/${node}/videos/${id}` : null;

/** サムネイルの URL（ID の形が違えば null）。 */
export const auroraThumbnailUrl = (node: string, id: string): string | null => {
  const base = auroraVideoPath(node, id);
  return base ? `${base}/thumbnail` : null;
};

/** 再生リストの URL（ID の形が違えば null）。 */
export const auroraPlaylistUrl = (node: string, id: string): string | null => {
  const base = auroraVideoPath(node, id);
  return base ? `${base}/hls/playlist.m3u8` : null;
};

/**
 * hls.js が読もうとしている URL が、この動画の HLS の決まった形か。
 * 再生リストに書かれた URL は edge が確かめているが、念のためブラウザでもこの形以外は読まない。
 */
export const isAllowedHlsUrl = (url: string, node: string, id: string): boolean => {
  const base = auroraVideoPath(node, id);
  if (!base) return false;
  try {
    const u = new URL(url, window.location.origin);
    if (u.origin !== window.location.origin || u.search || u.hash) return false;
    const prefix = `${base}/hls/`;
    return u.pathname.startsWith(prefix) && HLS_PATH_RE.test(u.pathname.slice(prefix.length));
  } catch {
    return false;
  }
};

/**
 * hls.js の FetchLoader の fetchSetup。この動画の HLS の決まった形の URL だけを、
 * ログインの情報（Authorization ヘッダー・Cookie）を付けずに、同じオリジンにだけ読みに行く。
 * 形の違う URL は読まずに誤りにする（Promise を断ると hls.js は読み込みの誤りとして扱う）。
 */
export const auroraHlsFetchSetup =
  (node: string, id: string) =>
  (context: { url: string }, initParams: RequestInit): Request | Promise<Request> => {
    if (!isAllowedHlsUrl(context.url, node, id)) return Promise.reject(new Error('blocked url'));
    const headers = new Headers(initParams.headers);
    headers.delete('Authorization');
    return new Request(new URL(context.url, window.location.origin).toString(), {
      ...initParams,
      headers,
      mode: 'same-origin',
      credentials: 'omit',
      redirect: 'error',
      referrerPolicy: 'no-referrer',
    });
  };

/** 相手の曲の API の基点（ID の形が違えば null）。 */
export const auroraMusicPath = (node: string, id: string): string | null =>
  isNodeId(node) && isMusicId(id) ? `/api/aurora/peers/${node}/music/${id}` : null;

/** 曲の再生リスト（マスター）の URL（ID の形が違えば null）。 */
export const auroraMusicPlaylistUrl = (node: string, id: string): string | null => {
  const base = auroraMusicPath(node, id);
  return base ? `${base}/hls/playlist.m3u8` : null;
};

/** この鯖の画面での、相手の曲の詳細ページのパス（ID の形が違えば null）。 */
export const auroraMusicPagePath = (node: string, id: string): string | null =>
  isNodeId(node) && isMusicId(id) ? `/aurora/${node}/music/${id}` : null;

/** hls.js が読もうとしている URL が、この曲の HLS の決まった形か（動画の isAllowedHlsUrl と同じ考え）。 */
export const isAllowedMusicHlsUrl = (url: string, node: string, id: string): boolean => {
  const base = auroraMusicPath(node, id);
  if (!base) return false;
  try {
    const u = new URL(url, window.location.origin);
    if (u.origin !== window.location.origin || u.search || u.hash) return false;
    const prefix = `${base}/hls/`;
    return u.pathname.startsWith(prefix) && MUSIC_HLS_PATH_RE.test(u.pathname.slice(prefix.length));
  } catch {
    return false;
  }
};

/**
 * 曲の HLS を読む hls.js の FetchLoader の fetchSetup（動画の auroraHlsFetchSetup と同じ決まり）。
 * この曲の HLS の決まった形の URL だけを、ログインの情報を付けずに、同じオリジンにだけ読みに行く。
 */
export const auroraMusicHlsFetchSetup =
  (node: string, id: string) =>
  (context: { url: string }, initParams: RequestInit): Request | Promise<Request> => {
    if (!isAllowedMusicHlsUrl(context.url, node, id)) return Promise.reject(new Error('blocked url'));
    const headers = new Headers(initParams.headers);
    headers.delete('Authorization');
    return new Request(new URL(context.url, window.location.origin).toString(), {
      ...initParams,
      headers,
      mode: 'same-origin',
      credentials: 'omit',
      redirect: 'error',
      referrerPolicy: 'no-referrer',
    });
  };

/** 曲の誤りの文。 */
export const auroraMusicErrorText = (err: unknown): string =>
  auroraErrorText(err, '曲を読み込めませんでした。', {
    403: 'この鯖の音楽は今は聴けません。',
    404: 'その曲は見つからないか、今は聴けません。',
  });

// サムネイルとして受け取る画像（core の allowedImageType と同じ。SVG などは受け取らない）
const THUMBNAIL_TYPES = ['image/jpeg', 'image/png', 'image/webp', 'image/gif'];
// core は 5 MiB を超えるサムネイルを返さない
const MAX_THUMBNAIL_BYTES = 5 * 1024 * 1024;

/**
 * サムネイルの画像（Blob）を、ログインの情報を送らない口で読む。決まった画像の種類・大きさでなければ投げる。
 */
const fetchThumbnail = async (url: string, signal?: AbortSignal): Promise<Blob> => {
  const res = await publicHttp.get<Blob>(url, {
    signal,
    timeout: 20000,
    responseType: 'blob',
    maxContentLength: MAX_THUMBNAIL_BYTES,
  });
  const blob = res.data;
  const ct = String(res.headers['content-type'] ?? '').split(';')[0].trim().toLowerCase();
  if (!(blob instanceof Blob) || !THUMBNAIL_TYPES.includes(ct) || blob.size === 0 || blob.size > MAX_THUMBNAIL_BYTES) {
    throw new AuroraUnavailableError();
  }
  // Blob の種類は、サーバーが付けた（確かめた）種類にそろえる
  return blob.type === ct ? blob : new Blob([blob], { type: ct });
};

export const auroraApi = {
  /** 状態。aurora-core がいない・応答の形が違うときは available=false を返す（投げない）。 */
  status: async (): Promise<AuroraPublicStatus> => {
    try {
      const res = await publicHttp.get('/api/aurora/status', { timeout: 10000 });
      if (!isObject(res.data)) return UNAVAILABLE;
      const d = res.data;
      return {
        installed: true,
        available: d.available !== false,
        enabled: bool(d.enabled),
        isolated: bool(d.isolated),
        name: cleanText(d.name, MAX_NAME_LEN),
        peers_online: Math.max(0, Math.floor(num(d.peers_online))),
        apps: (() => {
          const a = obj(d.apps);
          const enabled = bool(a.enabled);
          return {
            configured: bool(a.configured),
            enabled,
            peers_online: enabled ? Math.max(0, Math.floor(num(a.peers_online))) : 0,
          };
        })(),
        // 古い core は teams を返さない（＝使えない）
        teams: (() => {
          const t = obj(d.teams);
          const enabled = bool(t.enabled);
          return { enabled, peers_online: enabled ? Math.max(0, Math.floor(num(t.peers_online))) : 0 };
        })(),
        // music を返さない core は、動画と同じ条件（全体が有効・孤立していない）とみなす
        music: (() => {
          if (!isObject(d.music)) {
            const on = d.available !== false && bool(d.enabled) && !bool(d.isolated);
            return { enabled: on, peers_online: on ? Math.max(0, Math.floor(num(d.peers_online))) : 0 };
          }
          const m = d.music;
          const enabled = bool(m.enabled);
          return { enabled, peers_online: enabled ? Math.max(0, Math.floor(num(m.peers_online))) : 0 };
        })(),
      };
    } catch (err) {
      if (isCoreMissing(err)) return UNAVAILABLE;
      throw err;
    }
  },

  /** 見られる鯖の一覧。 */
  peers: async (): Promise<AuroraPeerSummary[]> => {
    const res = await publicHttp.get('/api/aurora/peers', { timeout: 10000 });
    const o = ensureObject(res.data);
    const seen = new Set<string>();
    const out: AuroraPeerSummary[] = [];
    for (const item of list(o.peers, 500)) {
      const p = obj(item);
      if (!isNodeId(p.node_id) || seen.has(p.node_id)) continue;
      seen.add(p.node_id);
      out.push({
        node_id: p.node_id,
        name: cleanText(p.name, MAX_NAME_LEN),
        online: bool(p.online),
        // 古い core（videos を返さない）の一覧は、動画を見てよい鯖だけだった
        videos: p.videos !== false,
        apps: bool(p.apps),
        teams: bool(p.teams),
        // music を返さない core は、動画を見てよい鯖を音楽も聴ける鯖とみなす
        music: p.music === undefined ? p.videos !== false : bool(p.music),
      });
    }
    return out;
  },

  /** つながっている鯖すべての動画（新しい順）。 */
  videos: async (q: string, signal?: AbortSignal): Promise<AuroraVideoList> => {
    const res = await publicHttp.get('/api/aurora/videos', { params: queryParams(q), signal, timeout: 30000 });
    return toVideoList(res.data);
  },

  /** 1 つの鯖の動画。 */
  peerVideos: async (node: string, q: string, signal?: AbortSignal): Promise<AuroraVideoList> => {
    const res = await publicHttp.get(`/api/aurora/peers/${needNode(node)}/videos`, { params: queryParams(q), signal, timeout: 20000 });
    return toVideoList(res.data, node);
  },

  /** 動画 1 件。 */
  video: async (node: string, id: string, signal?: AbortSignal): Promise<AuroraVideo> => {
    const base = auroraVideoPath(node, id);
    if (!base) throw new Error('bad id');
    const res = await publicHttp.get(base, { signal, timeout: 20000 });
    const v = toVideo(ensureObject(res.data), node);
    // 別の動画・別の鯖の動画が返ってきたら使わない
    if (!v || v.id !== id || v.node_id !== node) throw new AuroraUnavailableError();
    return v;
  },

  /**
   * サムネイルの画像（Blob）。<img src> で読むと Cookie が付くので、ログインの情報を送らない口で読む。
   * 決まった画像の種類でなければ投げる。画面は URL.createObjectURL で表示し、要らなくなったら revoke する。
   */
  thumbnail: async (node: string, id: string, signal?: AbortSignal): Promise<Blob> => {
    const url = auroraThumbnailUrl(node, id);
    if (!url) throw new Error('bad id');
    return fetchThumbnail(url, signal);
  },

  // --- 音楽（status().music.enabled のときだけ呼ぶ） ---

  /** つながっている鯖すべての曲（新しい順）。 */
  music: async (q: string, signal?: AbortSignal): Promise<AuroraMusicList> => {
    const res = await publicHttp.get('/api/aurora/music', { params: queryParams(q), signal, timeout: 30000 });
    return toMusicList(res.data);
  },

  /** 1 つの鯖の曲。 */
  peerMusic: async (node: string, q: string, signal?: AbortSignal): Promise<AuroraMusicList> => {
    const res = await publicHttp.get(`/api/aurora/peers/${needNode(node)}/music`, { params: queryParams(q), signal, timeout: 20000 });
    return toMusicList(res.data, node);
  },

  /** 曲 1 件。 */
  musicTrack: async (node: string, id: string, signal?: AbortSignal): Promise<AuroraMusic> => {
    const base = auroraMusicPath(node, id);
    if (!base) throw new Error('bad id');
    const res = await publicHttp.get(base, { signal, timeout: 20000 });
    const m = toMusic(ensureObject(res.data), node);
    // 別の曲・別の鯖の曲が返ってきたら使わない
    if (!m || m.id !== id || m.node_id !== node) throw new AuroraUnavailableError();
    return m;
  },

  /** ジャケット画像（Blob）。動画のサムネイルと同じ決まりで、ログインの情報を送らない口で読む。 */
  musicCover: async (node: string, id: string, signal?: AbortSignal): Promise<Blob> => {
    const base = auroraMusicPath(node, id);
    if (!base) throw new Error('bad id');
    return fetchThumbnail(`${base}/cover`, signal);
  },

  // --- ゲーム・静的サイト（4.13.7。status().apps.enabled のときだけ呼ぶ） ---

  /** つながっている鯖すべてのゲーム・静的サイト（新しい順）。使えないときは空。 */
  apps: async (kind: AuroraAppKind, q: string, signal?: AbortSignal): Promise<AuroraAppList> => {
    if (!isAppKind(kind)) throw new Error('bad kind');
    const res = await publicHttp.get(`/api/aurora/${appKindPath(kind)}`, { params: queryParams(q), signal, timeout: 30000 });
    return toAppList(res.data, kind);
  },

  /** 1 つの鯖のゲーム・静的サイト。 */
  peerApps: async (kind: AuroraAppKind, node: string, q: string, signal?: AbortSignal): Promise<AuroraAppList> => {
    if (!isAppKind(kind)) throw new Error('bad kind');
    const res = await publicHttp.get(`/api/aurora/peers/${needNode(node)}/${appKindPath(kind)}`, {
      params: queryParams(q),
      signal,
      timeout: 20000,
    });
    return toAppList(res.data, kind, node);
  },

  /** ゲーム・静的サイト 1 件。 */
  app: async (kind: AuroraAppKind, node: string, id: string, signal?: AbortSignal): Promise<AuroraApp> => {
    const base = auroraAppPath(kind, node, id);
    if (!base) throw new Error('bad id');
    const res = await publicHttp.get(base, { signal, timeout: 20000 });
    const a = toApp(ensureObject(res.data), kind, node);
    // 別のアプリ・別の鯖のアプリが返ってきたら使わない
    if (!a || a.id !== id || a.node_id !== node) throw new AuroraUnavailableError();
    return a;
  },

  /** ゲーム・静的サイトのサムネイル（動画のサムネイルと同じ決まり）。 */
  appThumbnail: async (kind: AuroraAppKind, node: string, id: string, signal?: AbortSignal): Promise<Blob> => {
    const base = auroraAppPath(kind, node, id);
    if (!base) throw new Error('bad id');
    return fetchThumbnail(`${base}/thumbnail`, signal);
  },

  // --- チーム（4.15.5。status().teams.enabled のときだけ呼ぶ） ---

  /** つながっている鯖すべての公開チーム。 */
  teams: async (q: string, signal?: AbortSignal): Promise<AuroraTeamList> => {
    const res = await publicHttp.get('/api/aurora/teams', { params: queryParams(q), signal, timeout: 30000 });
    return toTeamList(res.data);
  },

  /** 1 つの鯖の公開チーム。 */
  peerTeams: async (node: string, q: string, signal?: AbortSignal): Promise<AuroraTeamList> => {
    const res = await publicHttp.get(`/api/aurora/peers/${needNode(node)}/teams`, { params: queryParams(q), signal, timeout: 20000 });
    return toTeamList(res.data, node);
  },

  /** 公開チーム 1 件。 */
  team: async (node: string, token: string, signal?: AbortSignal): Promise<AuroraTeam> => {
    const base = auroraTeamPath(node, token);
    if (!base) throw new Error('bad token');
    const res = await publicHttp.get(base, { signal, timeout: 20000 });
    const t = toTeam(ensureObject(res.data), node);
    // 別のチーム・別の鯖のチームが返ってきたら使わない
    if (!t || t.token !== token || t.node_id !== node) throw new AuroraUnavailableError();
    return t;
  },

  /** 公開チームの投稿（新しい順に 50 件まで）。 */
  teamPosts: async (node: string, token: string, signal?: AbortSignal): Promise<AuroraTeamPost[]> => {
    const base = auroraTeamPath(node, token);
    if (!base) throw new Error('bad token');
    const res = await publicHttp.get(`${base}/posts`, { signal, timeout: 20000 });
    return toTeamPosts(res.data);
  },
};

// --- 管理者向け（共有の axios。AuthContext の interceptor が Authorization ヘッダーを付ける） ---

export type AlertPolicy = 'off' | 'warn' | 'auto';

/** store.Settings。 */
export interface AuroraSettings {
  enabled: boolean;
  /** 公開するコンテンツ：動画（4.17） */
  share_enabled: boolean;
  /** 公開するコンテンツ：音楽（古い edge は返さない＝動画と同じ値） */
  music_share_enabled: boolean;
  /** この鯖の利用者が、ほかの鯖のゲーム・静的サイトを見る（全体。4.13.1） */
  apps_view_enabled: boolean;
  /** 公開するコンテンツ：ゲーム */
  apps_share_enabled: boolean;
  /** 公開するコンテンツ：静的サイト（古い edge は返さない＝ゲームと同じ値） */
  sites_share_enabled: boolean;
  /** edge が音楽・静的サイトを動画・ゲームと別に決められるか（music_share_enabled・sites_share_enabled を返したか） */
  genres_split: boolean;
  /** この鯖の利用者が、ほかの鯖の公開チームを見る（全体。4.15.1。古い edge は返さない＝ false） */
  teams_view_enabled: boolean;
  /** この鯖の公開チームを相手に見せる（全体） */
  teams_share_enabled: boolean;
  /** 自動公開モード（4.14。古い edge は返さない＝ false） */
  public_mode: boolean;
  node_name: string;
  alert_policy: AlertPolicy;
  alert_threshold: number;
  quarantine_threshold: number;
}

export interface AuroraIsolation {
  isolated: boolean;
  reason: string;
  source: string;
  since: number;
}

/** 「by の鯖が（この鯖・その相手を）隔離した」という知らせ。 */
export interface AuroraReport {
  by: string;
  reason: string;
  at: number;
}

/** PeerStatus（4.7）。 */
export interface AuroraPeerStatus {
  node_id: string;
  name: string;
  endpoints: string[];
  enabled: boolean;
  /** 今やりとりしてよい相手か（有効・未隔離。自動の相手は公開モードが ON のときだけ。古い edge は返さない） */
  active?: boolean;
  allow_view: boolean;
  allow_share: boolean;
  /** この相手のゲーム・静的サイトを見る */
  allow_apps_view: boolean;
  /** この相手にこの鯖のゲーム・静的サイトを見せる */
  allow_apps_share: boolean;
  /** 相手が最後の心拍・hello で「この鯖にアプリを見せている」と知らせてきたか */
  remote_apps: boolean;
  /** この相手のチームを見る（4.15.1） */
  allow_teams_view: boolean;
  /** この相手にこの鯖のチームを見せる */
  allow_teams_share: boolean;
  /** 相手が最後の心拍・hello で「この鯖にチームを見せている」と知らせてきたか */
  remote_teams: boolean;
  /** この相手とログインを共有する（共通ログイン。招待の相手だけ。Docs/AuroraLogin.md） */
  allow_login: boolean;
  /** 相手もこの鯖とのログイン共有をオンにしていると知らせてきたか */
  remote_login: boolean;
  quarantined: boolean;
  quarantine_reason: string;
  quarantined_at: number;
  online: boolean;
  endpoint: string;
  last_handshake: number;
  last_heartbeat: number;
  remote_status: string;
  remote_version: string;
  rx_bytes: number;
  tx_bytes: number;
  score: number;
  reports: AuroraReport[];
  added_at: number;
  /** 初めてつながった時刻（0 は一度もつながっていない） */
  verified_at: number;
  /** 招待で足した相手か、自動公開モードで自動に足した相手か（古い edge は返さない＝招待） */
  origin: AuroraPeerOrigin;
  /** 紹介元のノード ID（紹介で足した自動の相手だけ。ほかは空） */
  introduced_by: string;
  /** 相手が自動公開モードだと知らせてきたか */
  remote_public: boolean;
}

export type AuroraPeerOrigin = 'invite' | 'public';

/** ブロックの一覧の 1 件（4.14.6）。 */
export interface AuroraPublicBlocked {
  node_id: string;
  reason: string;
  at: number;
}

/** Status.public（4.14.9）。 */
export interface AuroraPublicState {
  /** 公開モードが ON で、扉が開いている */
  enabled: boolean;
  /** 今の自動の相手の数と上限 */
  peers: number;
  max_peers: number;
  /** AURORA_PUBLIC_SEEDS */
  seeds: string[];
  blocked: AuroraPublicBlocked[];
  /** 最後に紹介を頼んだ時刻（0 はまだ） */
  last_exchange: number;
}

/** Status.tcp のうち、扉（4.14.2）の数。 */
export interface AuroraDoorCounters {
  door_requests: number;
  door_accepted: number;
  door_refused: number;
  door_limited: number;
}

/** Status（4.7）。 */
export interface AuroraStatus {
  node_id: string;
  name: string;
  version: string;
  tunnel_ip: string;
  endpoints: string[];
  listening: { udp: number; tcp: number; up: boolean };
  settings: AuroraSettings;
  isolation: AuroraIsolation;
  reported_us: AuroraReport[];
  peers: AuroraPeerStatus[];
  /** 自動公開モードの状態（古い edge は返さない＝ null。そのときは画面に公開モードを出さない） */
  public: AuroraPublicState | null;
  /** 扉の数（古い edge・tcp の無い応答は null） */
  door: AuroraDoorCounters | null;
}

/** monitor.Event。 */
export interface AuroraEvent {
  time: number;
  node_id: string;
  kind: string;
  detail: string;
  score: number;
}

/** POST /api/aurora/admin/invite の応答。 */
export interface AuroraInvite {
  code: string;
  node_id: string;
  name: string;
  endpoints: string[];
  expires_at: number;
}

/** POST /api/aurora/admin/invite/inspect の応答（サーバーが読んだ招待コードの中身。登録はしない）。 */
export interface AuroraInviteInspection {
  node_id: string;
  name: string;
  endpoints: string[];
  issued_at: number;
  expires_at: number;
  already_registered: boolean;
  /** トンネルのアドレスがぶつかる相手がいるときの理由（英語。auroraCodeText で日本語にする）。無ければ空。 */
  conflict: string;
}

export interface AuroraPeerPatch {
  name?: string;
  enabled?: boolean;
  allow_view?: boolean;
  allow_share?: boolean;
  allow_apps_view?: boolean;
  allow_apps_share?: boolean;
  allow_teams_view?: boolean;
  allow_teams_share?: boolean;
  allow_login?: boolean;
}

/** 管理者が打ち込む「アドレスで繋ぐ」の接続先の形（tcp://ホスト:ポート。ホストは名前・IPv4・[IPv6]）。細かい確かめは edge が行う。 */
export const PUBLIC_ENDPOINT_RE = /^tcp:\/\/(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?):([0-9]{1,5})$/;
export const MAX_ENDPOINT_LEN = 300;

/** 「アドレスで繋ぐ」に入れた接続先の形の誤り（よければ空）。 */
export const publicEndpointProblem = (raw: string): string => {
  const s = raw.trim();
  if (!s) return '';
  if (s.length > MAX_ENDPOINT_LEN) return 'アドレスが長すぎます。';
  if (!/^tcp:\/\//i.test(s)) return 'tcp:// で始めてください（扉は TCP の待ち受けだけです）。';
  const m = PUBLIC_ENDPOINT_RE.exec(s);
  if (!m) return 'tcp://ホスト:ポート の形にしてください（例：tcp://example.com:7443、tcp://[2001:db8::1]:7443）。';
  const port = Number(m[2]);
  if (!(port >= 1 && port <= 65535)) return 'ポートは 1〜65535 にしてください。';
  return '';
};

const toReport = (v: unknown): AuroraReport | null => {
  const o = obj(v);
  if (!isNodeId(o.by)) return null;
  return { by: o.by, reason: cleanText(o.reason, MAX_REASON_LEN), at: num(o.at) };
};

const toReports = (v: unknown): AuroraReport[] =>
  list(v, 100).map(toReport).filter((r): r is AuroraReport => r !== null);

const toSettings = (v: unknown): AuroraSettings => {
  const o = obj(v);
  const p = o.alert_policy;
  return {
    enabled: bool(o.enabled),
    share_enabled: bool(o.share_enabled),
    music_share_enabled: typeof o.music_share_enabled === 'boolean' ? o.music_share_enabled : bool(o.share_enabled),
    apps_view_enabled: bool(o.apps_view_enabled),
    apps_share_enabled: bool(o.apps_share_enabled),
    sites_share_enabled: typeof o.sites_share_enabled === 'boolean' ? o.sites_share_enabled : bool(o.apps_share_enabled),
    genres_split: typeof o.music_share_enabled === 'boolean' && typeof o.sites_share_enabled === 'boolean',
    teams_view_enabled: bool(o.teams_view_enabled),
    teams_share_enabled: bool(o.teams_share_enabled),
    public_mode: bool(o.public_mode),
    node_name: cleanText(o.node_name, MAX_NAME_LEN),
    alert_policy: p === 'off' || p === 'warn' || p === 'auto' ? p : 'auto',
    alert_threshold: num(o.alert_threshold, 2),
    quarantine_threshold: num(o.quarantine_threshold, 100),
  };
};

const toPeerStatus = (v: unknown): AuroraPeerStatus | null => {
  const o = obj(v);
  if (!isNodeId(o.node_id)) return null;
  return {
    node_id: o.node_id,
    name: cleanText(o.name, MAX_NAME_LEN),
    endpoints: strings(o.endpoints, 8, 300),
    enabled: bool(o.enabled),
    allow_view: bool(o.allow_view),
    allow_share: bool(o.allow_share),
    allow_apps_view: bool(o.allow_apps_view),
    allow_apps_share: bool(o.allow_apps_share),
    remote_apps: bool(o.remote_apps),
    allow_teams_view: bool(o.allow_teams_view),
    allow_teams_share: bool(o.allow_teams_share),
    remote_teams: bool(o.remote_teams),
    allow_login: bool(o.allow_login),
    remote_login: bool(o.remote_login),
    quarantined: bool(o.quarantined),
    quarantine_reason: cleanText(o.quarantine_reason, MAX_REASON_LEN),
    quarantined_at: num(o.quarantined_at),
    online: bool(o.online),
    endpoint: cleanText(o.endpoint, 300),
    last_handshake: num(o.last_handshake),
    last_heartbeat: num(o.last_heartbeat),
    remote_status: cleanText(o.remote_status, 32),
    remote_version: cleanText(o.remote_version, 64),
    rx_bytes: num(o.rx_bytes),
    tx_bytes: num(o.tx_bytes),
    score: num(o.score),
    reports: toReports(o.reports),
    added_at: num(o.added_at),
    verified_at: num(o.verified_at),
    origin: o.origin === 'public' ? 'public' : 'invite',
    introduced_by: isNodeId(o.introduced_by) ? o.introduced_by : '',
    remote_public: bool(o.remote_public),
  };
};

const toPublicState = (v: unknown): AuroraPublicState | null => {
  if (!isObject(v)) return null;
  const seen = new Set<string>();
  const blocked: AuroraPublicBlocked[] = [];
  for (const item of list(v.blocked, 300)) {
    const b = obj(item);
    if (!isNodeId(b.node_id) || seen.has(b.node_id)) continue;
    seen.add(b.node_id);
    // node_id_display は使わず、確かめたノード ID から画面で作る
    blocked.push({ node_id: b.node_id, reason: cleanText(b.reason, MAX_REASON_LEN), at: num(b.at) });
  }
  return {
    enabled: bool(v.enabled),
    peers: Math.max(0, Math.floor(num(v.peers))),
    max_peers: Math.max(0, Math.floor(num(v.max_peers, 32))),
    seeds: strings(v.seeds, 8, MAX_ENDPOINT_LEN),
    blocked,
    last_exchange: num(v.last_exchange),
  };
};

const toDoorCounters = (v: unknown): AuroraDoorCounters | null => {
  if (!isObject(v) || !('door_requests' in v)) return null;
  const n = (x: unknown) => Math.max(0, Math.floor(num(x)));
  return {
    door_requests: n(v.door_requests),
    door_accepted: n(v.door_accepted),
    door_refused: n(v.door_refused),
    door_limited: n(v.door_limited),
  };
};

const needPeerStatus = (data: unknown): AuroraPeerStatus => {
  const p = toPeerStatus(ensureObject(data));
  if (!p) throw new AuroraUnavailableError();
  return p;
};

const toStatus = (data: unknown): AuroraStatus => {
  const o = ensureObject(data);
  if (!isNodeId(o.node_id)) throw new AuroraUnavailableError();
  const l = obj(o.listening);
  const iso = obj(o.isolation);
  return {
    node_id: o.node_id,
    name: cleanText(o.name, MAX_NAME_LEN),
    version: cleanText(o.version, 64),
    tunnel_ip: cleanText(o.tunnel_ip, 64),
    endpoints: strings(o.endpoints, 8, 300),
    listening: { udp: num(l.udp), tcp: num(l.tcp), up: bool(l.up) },
    settings: toSettings(o.settings),
    isolation: {
      isolated: bool(iso.isolated),
      reason: cleanText(iso.reason, MAX_REASON_LEN),
      source: cleanText(iso.source, 64),
      since: num(iso.since),
    },
    reported_us: toReports(o.reported_us),
    peers: list(o.peers, 500).map(toPeerStatus).filter((p): p is AuroraPeerStatus => p !== null),
    public: toPublicState(o.public),
    door: toDoorCounters(o.tcp),
  };
};

const toEvents = (data: unknown): AuroraEvent[] =>
  list(ensureObject(data).events, 500).map((e) => {
    const o = obj(e);
    return {
      time: num(o.time),
      node_id: isNodeId(o.node_id) ? o.node_id : '',
      kind: cleanText(o.kind, 40),
      detail: cleanText(o.detail, 300),
      score: num(o.score),
    };
  });

const ADMIN_TIMEOUT = 15000;

export const auroraAdminApi = {
  status: async (): Promise<AuroraStatus> =>
    toStatus((await axios.get('/api/aurora/admin/status', { timeout: ADMIN_TIMEOUT })).data),

  events: async (limit = 100): Promise<AuroraEvent[]> =>
    toEvents((await axios.get('/api/aurora/admin/events', { params: { limit }, timeout: ADMIN_TIMEOUT })).data),

  createInvite: async (ttlHours: number): Promise<AuroraInvite> => {
    const o = ensureObject((await axios.post('/api/aurora/admin/invite', { ttl_hours: ttlHours }, { timeout: ADMIN_TIMEOUT })).data);
    const code = typeof o.code === 'string' ? o.code.trim() : '';
    if (!code.startsWith(INVITE_PREFIX) || code.length > MAX_INVITE_LEN) throw new AuroraUnavailableError();
    return {
      code,
      node_id: isNodeId(o.node_id) ? o.node_id : '',
      name: cleanText(o.name, MAX_NAME_LEN),
      endpoints: strings(o.endpoints, 8, 300),
      expires_at: num(o.expires_at),
    };
  },

  /**
   * 招待コードを、取り込むときと同じ検査で読んでもらう（登録はしない）。画面はここで返ったノード ID を相手と確かめさせる
   * （ブラウザーで JSON を読み直すと、同じ名前の項目が重なった招待などで、サーバーと別の値を読まされることがある）。
   */
  inspectInvite: async (invite: string): Promise<AuroraInviteInspection> => {
    const o = ensureObject((await axios.post('/api/aurora/admin/invite/inspect', { invite }, { timeout: ADMIN_TIMEOUT })).data);
    if (!isNodeId(o.node_id)) throw new AuroraUnavailableError();
    return {
      node_id: o.node_id,
      name: cleanText(o.name, MAX_NAME_LEN),
      endpoints: strings(o.endpoints, 8, 300),
      issued_at: num(o.issued_at),
      expires_at: num(o.expires_at),
      already_registered: bool(o.already_registered),
      conflict: cleanText(o.conflict, 400),
    };
  },

  /** 相手を追加する。expectedNodeId は inspectInvite で確かめたノード ID（違えばサーバーが断る）。 */
  addPeer: async (invite: string, allowView: boolean, allowShare: boolean, expectedNodeId: string): Promise<AuroraPeerStatus> =>
    needPeerStatus(
      (
        await axios.post(
          '/api/aurora/admin/peers',
          { invite, allow_view: allowView, allow_share: allowShare, expected_node_id: needNode(expectedNodeId) },
          { timeout: ADMIN_TIMEOUT },
        )
      ).data,
    ),

  updatePeer: async (node: string, patch: AuroraPeerPatch): Promise<AuroraPeerStatus> =>
    needPeerStatus((await axios.patch(`/api/aurora/admin/peers/${needNode(node)}`, patch, { timeout: ADMIN_TIMEOUT })).data),

  deletePeer: async (node: string): Promise<void> => {
    await axios.delete(`/api/aurora/admin/peers/${needNode(node)}`, { timeout: ADMIN_TIMEOUT });
  },

  releasePeer: async (node: string): Promise<AuroraPeerStatus> =>
    needPeerStatus((await axios.post(`/api/aurora/admin/peers/${needNode(node)}/release`, {}, { timeout: ADMIN_TIMEOUT })).data),

  /** 自動の相手を「残す」（招待の相手に変える。4.14.8。戻せない）。 */
  keepPeer: async (node: string): Promise<AuroraPeerStatus> =>
    needPeerStatus(
      (await axios.patch(`/api/aurora/admin/peers/${needNode(node)}`, { origin: 'invite' }, { timeout: ADMIN_TIMEOUT })).data,
    ),

  /** アドレスで繋ぐ（4.14.4）。扉の往復で最大 10 秒ほどかかる。 */
  publicJoin: async (endpoint: string): Promise<AuroraPeerStatus> => {
    const ep = endpoint.trim();
    if (publicEndpointProblem(ep) || !ep) throw new Error('bad endpoint');
    return needPeerStatus((await axios.post('/api/aurora/admin/public/join', { endpoint: ep }, { timeout: 30000 })).data);
  },

  /** ブロックの一覧から外す（4.14.6）。 */
  unblockPublic: async (node: string): Promise<void> => {
    await axios.delete(`/api/aurora/admin/public/blocked/${needNode(node)}`, { timeout: ADMIN_TIMEOUT });
  },

  updateSettings: async (settings: Partial<AuroraSettings>): Promise<AuroraStatus> =>
    toStatus((await axios.put('/api/aurora/admin/settings', settings, { timeout: ADMIN_TIMEOUT })).data),

  isolate: async (reason: string): Promise<AuroraStatus> =>
    toStatus((await axios.post('/api/aurora/admin/isolate', { reason }, { timeout: 30000 })).data),

  releaseIsolation: async (code: string): Promise<AuroraStatus> =>
    toStatus((await axios.post('/api/aurora/admin/release-isolation', { code }, { timeout: 30000 })).data),
};

// --- 招待コードの下見（表示だけ。署名・期限・鍵の一致はサーバーが確かめる） ---

export interface InvitePreview {
  name: string;
  node_id: string;
  endpoints: string[];
  issued_at: number;
  expires_at: number;
}

const B64URL_RE = /^[A-Za-z0-9_-]+$/;

const decodeBase64Url = (s: string): string => {
  const b64 = s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4);
  const bin = atob(b64);
  const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
  return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
};

/** 貼られた招待コードを整える（途中の改行・空白は取り除く。base64url と接頭辞には空白が無い）。 */
export const normalizeInviteCode = (raw: string): string => raw.replace(/\s+/g, '');

/**
 * 招待コード（"aurora1." + base64url(JSON) + "." + base64url(署名)）の真ん中を読んで、名前・ノード ID・接続先を返す。
 * 形が違えば null。ここでは署名を確かめない（表示のためだけ）。
 */
export const previewInvite = (raw: string): InvitePreview | null => {
  const code = normalizeInviteCode(raw);
  if (code.length > MAX_INVITE_LEN || !code.startsWith(INVITE_PREFIX)) return null;
  const parts = code.split('.');
  if (parts.length !== 3 || !B64URL_RE.test(parts[1]) || !B64URL_RE.test(parts[2])) return null;
  let data: unknown;
  try {
    data = JSON.parse(decodeBase64Url(parts[1]));
  } catch {
    return null;
  }
  if (!isObject(data) || data.v !== 1 || !isNodeId(data.node_id)) return null;
  if (typeof data.ed !== 'string' || typeof data.wg !== 'string') return null;
  if (data.ep !== undefined && data.ep !== null && !Array.isArray(data.ep)) return null;
  const endpoints = list(data.ep, 8).filter((e): e is string => typeof e === 'string');
  if (endpoints.length > 4 || endpoints.some((e) => e.length > 300 || !/^(udp|tcp):\/\/\S+$/.test(e))) return null;
  return {
    name: cleanText(data.name, MAX_NAME_LEN),
    node_id: data.node_id,
    endpoints: endpoints.map((e) => cleanText(e, 300)),
    issued_at: num(data.iat),
    expires_at: num(data.exp),
  };
};

// --- 表示の手伝い ---

/** Unix 秒を日時の文字列にする（0 なら「まだ」）。 */
export const formatUnixTime = (sec: number): string => (sec > 0 ? new Date(sec * 1000).toLocaleString('ja-JP') : 'まだ');

/** Unix 秒を「3 分前」のような文字列にする。 */
export const formatAgo = (sec: number, nowMs = Date.now()): string => {
  if (sec <= 0) return 'まだ';
  const d = Math.floor(nowMs / 1000 - sec);
  if (d < 0) return formatUnixTime(sec);
  if (d < 60) return `${d} 秒前`;
  if (d < 3600) return `${Math.floor(d / 60)} 分前`;
  if (d < 86400) return `${Math.floor(d / 3600)} 時間前`;
  return formatUnixTime(sec);
};

/** バイト数を読みやすくする。 */
export const formatBytes = (n: number): string => {
  if (!(n > 0)) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v >= 10 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
};

/** RFC3339 の日時を日付の文字列にする（読めなければ空）。 */
export const formatDate = (s: string): string => {
  const t = Date.parse(s);
  return Number.isNaN(t) ? '' : new Date(t).toLocaleDateString('ja-JP');
};
