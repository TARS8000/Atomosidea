import { jwtDecode } from 'jwt-decode';

/**
 * ログイン状態の更新（auth-worker の session.go と対になる）。
 *
 * - アクセストークン（JWT）は 15 分ほどで切れる。localStorage の 'token' に置き、各ページはこれまでどおり使う。
 * - 更新用のトークンは HttpOnly Cookie（Path=/api/auth）にあり、JavaScript からは読めない。
 *   POST /api/auth/refresh を呼ぶとブラウザが Cookie を付けて送り、新しいアクセストークンが返る。
 * - 同じタブで同時に何度も呼ばれても、実際の通信は 1 回にまとめる。
 * - 別のタブが同時に更新すると 409 が返るので、少し待って送り直す（そのあいだに新しい Cookie が届いている）。
 * - 端末の時計がずれていても早すぎ・遅すぎにならないよう、トークンの iat（サーバーの時刻）との差を覚えておく。
 */

const TOKEN_KEY = 'token';
const MUST_CHANGE_KEY = 'mustChangePassword';
const CLOCK_SKEW_KEY = 'tokenClockSkewMs';

export type RefreshResult =
  | { token: string }
  // expired: もう一度ログインが要る / network: 通信できなかった（ログイン状態は消さない）
  | { error: 'expired' | 'network' };

export const getStoredToken = (): string | null => localStorage.getItem(TOKEN_KEY);

type TokenTimes = { exp: number; iat?: number };

const decodeTimes = (token: string): TokenTimes | null => {
  try {
    const t = jwtDecode<TokenTimes>(token);
    return typeof t.exp === 'number' ? t : null;
  } catch {
    return null;
  }
};

/** 新しいトークンを保存し、サーバーの時刻と端末の時刻の差（iat から見積もる）を覚える。 */
export const storeToken = (token: string) => {
  localStorage.setItem(TOKEN_KEY, token);
  const t = decodeTimes(token);
  if (t?.iat) {
    localStorage.setItem(CLOCK_SKEW_KEY, String(t.iat * 1000 - Date.now()));
  } else {
    localStorage.removeItem(CLOCK_SKEW_KEY);
  }
};

export const clearStoredToken = () => {
  localStorage.removeItem(TOKEN_KEY);
  localStorage.removeItem(CLOCK_SKEW_KEY);
};

/** サーバーの時刻で見た「今」（ミリ秒）。 */
const serverNow = (): number => {
  const skew = Number(localStorage.getItem(CLOCK_SKEW_KEY));
  // 1 日を超える差は読み違いとみなして使わない
  return Date.now() + (Number.isFinite(skew) && Math.abs(skew) < 86_400_000 ? skew : 0);
};

/**
 * トークンが切れている、または切れかけているなら true。読めないトークンも true。
 * marginSec を省くと、有効期間の 1/4（最大 120 秒）を余裕にとる（大きなアップロードの途中で切れにくくする）。
 */
export const tokenExpiresSoon = (token: string, marginSec?: number): boolean => {
  const t = decodeTimes(token);
  if (!t) return true;
  let margin = marginSec;
  if (margin === undefined) {
    const lifetime = t.iat ? t.exp - t.iat : 15 * 60;
    margin = Math.min(120, Math.max(10, Math.floor(lifetime / 4)));
  }
  return serverNow() >= (t.exp - margin) * 1000;
};

/** 管理者が出した仮パスワードでログインしたかどうか（パスワードを変えるまで設定画面へ案内する）。 */
export const MUST_CHANGE_EVENT = 'atm:must-change-password';
export const setMustChangePassword = (value: boolean) => {
  if (value) localStorage.setItem(MUST_CHANGE_KEY, '1');
  else localStorage.removeItem(MUST_CHANGE_KEY);
  window.dispatchEvent(new Event(MUST_CHANGE_EVENT));
};
export const mustChangePassword = (): boolean => localStorage.getItem(MUST_CHANGE_KEY) === '1';

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

let inflight: Promise<RefreshResult> | null = null;

/** 更新用 Cookie で新しいアクセストークンをもらい、localStorage に入れる。 */
export function refreshAccessToken(): Promise<RefreshResult> {
  if (inflight) return inflight;
  inflight = (async (): Promise<RefreshResult> => {
    const before = getStoredToken();
    for (let attempt = 0; attempt < 4; attempt++) {
      // 別のタブが先に更新していれば、それを使う
      const current = getStoredToken();
      if (current && current !== before && !tokenExpiresSoon(current)) {
        return { token: current };
      }
      let res: Response;
      try {
        // axios の interceptor を通さないよう fetch を使う（通すと更新が更新を呼んでしまう）
        res = await fetch('/api/auth/refresh', { method: 'POST', credentials: 'same-origin' });
      } catch {
        return { error: 'network' };
      }
      if (res.ok) {
        let data: { token?: string; must_change_password?: boolean };
        try {
          data = (await res.json()) as typeof data;
        } catch {
          return { error: 'network' };
        }
        if (!data.token) return { error: 'network' };
        storeToken(data.token);
        if (data.must_change_password) setMustChangePassword(true);
        return { token: data.token };
      }
      if (res.status === 409) {
        await sleep(300 * (attempt + 1));
        continue;
      }
      if (res.status === 401) return { error: 'expired' };
      // 429・5xx などは一時的なものとして扱う
      return { error: 'network' };
    }
    return { error: 'network' };
  })().finally(() => {
    inflight = null;
  });
  return inflight;
}

/** ログインが切れた（更新もできなかった）ことをアプリに知らせるイベント名（AuthContext が受け取る）。 */
export const SESSION_EXPIRED_EVENT = 'atm:session-expired';
