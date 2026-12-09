import { jwtDecode } from 'jwt-decode';

/**
 * ログイン状態の更新（auth-worker の session.go と対になる）。
 *
 * - アクセストークン（JWT）は 15 分ほどで切れる。localStorage の 'token' に置き、各ページはこれまでどおり使う。
 * - 更新用のトークンは HttpOnly Cookie（Path=/api/auth）にあり、JavaScript からは読めない。
 *   POST /api/auth/refresh を呼ぶとブラウザが Cookie を付けて送り、新しいアクセストークンが返る。
 * - 同じタブで同時に何度も呼ばれても、実際の通信は 1 回にまとめる。
 * - 別のタブが同時に更新すると 409 が返るので、少し待って送り直す（そのあいだに新しい Cookie が届いている）。
 */

const TOKEN_KEY = 'token';
const MUST_CHANGE_KEY = 'mustChangePassword';

export type RefreshResult =
  | { token: string }
  // expired: もう一度ログインが要る / network: 通信できなかった（ログイン状態は消さない）
  | { error: 'expired' | 'network' };

export const getStoredToken = (): string | null => localStorage.getItem(TOKEN_KEY);

/** トークンが切れている、または marginSec 秒以内に切れるなら true。読めないトークンも true。 */
export const tokenExpiresSoon = (token: string, marginSec = 30): boolean => {
  try {
    const { exp } = jwtDecode<{ exp: number }>(token);
    return Date.now() >= (exp - marginSec) * 1000;
  } catch {
    return true;
  }
};

/** 管理者が出した仮パスワードでログインしたかどうか（パスワードを変えるまで設定画面へ案内する）。 */
export const setMustChangePassword = (value: boolean) => {
  if (value) localStorage.setItem(MUST_CHANGE_KEY, '1');
  else localStorage.removeItem(MUST_CHANGE_KEY);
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
        const data = (await res.json()) as { token?: string; must_change_password?: boolean };
        if (!data.token) return { error: 'network' };
        localStorage.setItem(TOKEN_KEY, data.token);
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
