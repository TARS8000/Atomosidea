/**
 * ID 鯖のログイン画面へ飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5）の、ブラウザーの中の覚え。
 *
 *  - ID 鯖：作品鯖から飛んできた行きの値（#h=）を sessionStorage に置き、ふつうのログイン・登録・2 段階認証・Google の
 *    どれを通っても、ログインできたら /aurora/continue へ戻って作品鯖へ返す。値は URL から消す（履歴・Referer に残さない）。
 *  - 作品鯖：自分からログアウトした直後の「ログイン」では、ID 鯖で黙って入らずログイン画面を出してもらう（prompt=login）。
 */

const CONTINUE_KEY = 'aurora_id_continue';
const LOGGED_OUT_KEY = 'aurora_id_logged_out';
// 作品鯖の要求の期限（10 分）。それより古い値は捨てる
const CONTINUE_TTL_MS = 10 * 60 * 1000;

export interface PendingContinue {
  h: string;
  /** 'login'：ログイン画面を必ず出す（まだ出していない）。'register'：登録の画面から */
  p: '' | 'login' | 'register';
  at: number;
}

const HANDLE_RE = /^[A-Za-z0-9_-]{43}$/;

/** URL のフラグメント（#h=...&p=...）を読み、覚えて、URL から消す。読めたら true。 */
export const takeContinueFromHash = (): boolean => {
  const hash = window.location.hash.replace(/^#/, '');
  if (!hash) return false;
  const params = new URLSearchParams(hash);
  const h = params.get('h') || '';
  // 値を URL・履歴に残さない（読めても読めなくても消す）
  window.history.replaceState(window.history.state, '', window.location.pathname + window.location.search);
  if (!HANDLE_RE.test(h)) return false;
  const p = params.get('p');
  const v: PendingContinue = { h, p: p === 'login' || p === 'register' ? p : '', at: Date.now() };
  try {
    sessionStorage.setItem(CONTINUE_KEY, JSON.stringify(v));
  } catch {
    return false;
  }
  return true;
};

export const pendingContinue = (): PendingContinue | null => {
  try {
    const raw = sessionStorage.getItem(CONTINUE_KEY);
    if (!raw) return null;
    const v = JSON.parse(raw) as PendingContinue;
    if (!v || !HANDLE_RE.test(v.h) || typeof v.at !== 'number' || Date.now() - v.at > CONTINUE_TTL_MS) {
      sessionStorage.removeItem(CONTINUE_KEY);
      return null;
    }
    return v;
  } catch {
    return null;
  }
};

export const updatePendingContinue = (patch: Partial<PendingContinue>) => {
  const v = pendingContinue();
  if (!v) return;
  try {
    sessionStorage.setItem(CONTINUE_KEY, JSON.stringify({ ...v, ...patch }));
  } catch {
    // 置けなければ、そのまま（ログインのあとトップに出る）
  }
};

export const clearPendingContinue = () => {
  try {
    sessionStorage.removeItem(CONTINUE_KEY);
  } catch {
    // 何もしない
  }
};

/**
 * ログインできたあとに開くページ：作品鯖へ戻る途中なら /aurora/continue、そうでなければ fallback。
 * ここで呼ぶのはログイン・登録の画面を通ったあとなので、「ログイン画面を必ず出す」（p=login）の印はもう済んだことにする
 * （ID 鯖のログインが期限切れで、/aurora/continue を通らずにログイン画面へ来た場合も、戻ってからまたログアウトしない）。
 */
export const afterLoginPath = (fallback: string): string => {
  if (!pendingContinue()) return fallback;
  updatePendingContinue({ p: '' });
  return '/aurora/continue';
};

/** 作品鯖へ戻る途中か（ID 鯖の設定の画面などで「作品鯖へ戻る」を出す） */
export const continuing = (): boolean => !!pendingContinue();

/** アプリの入口（ログインの読み込みより前）で 1 回：/aurora/continue#h=... の値を覚えて URL から消す。 */
export const takeContinueAtEntry = () => {
  if (typeof window === 'undefined' || window.location.pathname !== '/aurora/continue') return;
  takeContinueFromHash();
};

// ---- 作品鯖：続けて飛びすぎないように（戻った作品鯖がすぐまたログイン画面へ送る、をくり返さない） ----

const AUTO_KEY = 'aurora_id_auto_starts';
const AUTO_WINDOW_MS = 60 * 1000;
const AUTO_MAX = 3;

/** 自動で ID 鯖へ移ってよいか（60 秒に 3 回まで）。よければ数える。 */
export const allowAutoStart = (): boolean => {
  try {
    const now = Date.now();
    const list = (JSON.parse(sessionStorage.getItem(AUTO_KEY) || '[]') as number[]).filter((t) => typeof t === 'number' && now - t < AUTO_WINDOW_MS);
    if (list.length >= AUTO_MAX) return false;
    list.push(now);
    sessionStorage.setItem(AUTO_KEY, JSON.stringify(list));
    return true;
  } catch {
    return true;
  }
};

/** ログインできた（作品鯖）：数え直す */
export const resetAutoStarts = () => {
  try {
    sessionStorage.removeItem(AUTO_KEY);
  } catch {
    // 何もしない
  }
};

/** 作品鯖：自分からログアウトした（次の「ログイン」は ID 鯖のログイン画面を必ず出す）。 */
export const markLoggedOut = () => {
  try {
    localStorage.setItem(LOGGED_OUT_KEY, '1');
  } catch {
    // 何もしない
  }
};

export const loggedOutRecently = (): boolean => {
  try {
    return localStorage.getItem(LOGGED_OUT_KEY) === '1';
  } catch {
    return false;
  }
};

export const clearLoggedOut = () => {
  try {
    localStorage.removeItem(LOGGED_OUT_KEY);
  } catch {
    // 何もしない
  }
};

/** ログインのあとに戻るページ（作品鯖の中のパスだけ。サーバーも同じ決まりで確かめる）。 */
export const returnPathFrom = (from: unknown): string => {
  if (typeof from !== 'string' || !from.startsWith('/') || from.startsWith('//') || from.startsWith('/\\')) return '/';
  if (from === '/login' || from.startsWith('/login?') || from.startsWith('/login/') || from.startsWith('/aurora/login-return')) return '/';
  return from;
};
