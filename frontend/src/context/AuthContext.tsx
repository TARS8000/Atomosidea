import { createContext, useState, useContext, useEffect, useRef, ReactNode, useCallback } from 'react';
import { markLoggedOut } from '../api/idLoginFlow';
import { Alert, Snackbar } from '@mui/material';
import { jwtDecode } from 'jwt-decode';
import axios, { AxiosError, InternalAxiosRequestConfig } from 'axios';
import { useLocation, useNavigate } from 'react-router-dom';
import {
  MUST_CHANGE_EVENT,
  SESSION_EXPIRED_EVENT,
  clearStoredToken,
  getStoredToken,
  mustChangePassword,
  refreshAccessToken,
  setMustChangePassword,
  storeToken,
  tokenExpiresSoon,
} from '../api/session';

// ★ UUID v7 化に伴い userID を string に変更
// ログイン中ユーザーの情報。プロフィール API と JWT の内容から組み立てる。
export interface User {
  userID: string;
  username: string;
  isAdmin: boolean;
  iconUrl?: string;
  // 認証方式（'local' / 'google'）。/api/auth/me から取得し、取得できなければ未設定
  provider?: string;
  // プロフィールの状態（'pending' は初回プロフィール設定が未完了）
  status?: string;
  bio?: string;
  backgroundImageUrl?: string;
  /** ほかの鯖のアカウント（共通ログイン。Docs/AuroraLogin.md）なら、そのホーム鯖 */
  home?: AuthHome | null;
  /** ほかの鯖へのログインを許可できるか（この鯖がホーム鯖になれて、管理者でなく、ほかの鯖のアカウントでもない） */
  auroraCanApprove?: boolean;
}

export interface AuthHome {
  node_id: string;
  node_id_display: string;
  name: string;
}

// useAuth() で参照できる認証状態と操作。
interface AuthContextType {
  // トークンを保持していれば true（ユーザー情報の取得完了とは限らない）
  isAuthenticated: boolean;
  // 起動時のユーザー情報読み込み中なら true
  isLoading: boolean;
  user: User | null;
  token: string | null;
  login: (token: string) => void;
  logout: () => void;
  updateUser: (newUserData: Partial<User>) => void;
}

// 認証状態を配るコンテキスト。AuthProvider の外では undefined になる。
const AuthContext = createContext<AuthContextType | undefined>(undefined);

// このサイトの API（/api/...）か。外部の URL にはトークンを付けず、更新もしない
const apiPath = (url?: string): string | null => {
  if (!url) return null;
  try {
    const u = new URL(url, window.location.origin);
    if (u.origin !== window.location.origin || !u.pathname.startsWith('/api/')) return null;
    return u.pathname;
  } catch {
    return null;
  }
};

// 更新しなくてよい（ログイン前・ログアウト・更新そのもの）API。ここへの 401 は「ログインが切れた」ではない
const isPublicAuthPath = (path: string): boolean =>
  /^\/api\/auth\/(login|login\/mfa|register|refresh|logout|config|oauth\/exchange)$/.test(path);

const setAuthHeader = (config: InternalAxiosRequestConfig, token: string) => {
  // AxiosHeaders なら set() を使い、プレーンなオブジェクトなら直接代入する
  if (config.headers && typeof config.headers.set === 'function') {
    config.headers.set('Authorization', `Bearer ${token}`);
  } else {
    config.headers = (config.headers || {}) as InternalAxiosRequestConfig['headers'];
    (config.headers as Record<string, string>)['Authorization'] = `Bearer ${token}`;
  }
};

const notifyExpired = () => window.dispatchEvent(new Event(SESSION_EXPIRED_EVENT));

// ★ Axios Interceptor: このサイトの API（/api/...）へのリクエストに Authorization ヘッダーを付与
// localStorage のトークンをリクエストごとに読み直して付与する。
// そのため、呼び出し側で個別に指定した Authorization ヘッダーもこの値で上書きされる。
// トークンが切れかけていたら、送る前に更新用 Cookie で作り直す（api/session.ts）。
axios.interceptors.request.use(
    async (config) => {
      const path = apiPath(config.url);
      if (!path) return config;
      let token = getStoredToken();
      if (token && !isPublicAuthPath(path) && tokenExpiresSoon(token)) {
        const result = await refreshAccessToken();
        if ('token' in result) {
          token = result.token;
        } else {
          if (result.error === 'expired') notifyExpired();
          // 作り直せず、もう切れているトークンは付けない（付けても 401 になるだけ）
          if (tokenExpiresSoon(token, 0)) token = null;
        }
      }
      if (token) {
        setAuthHeader(config, token);
      }
      return config;
    },
    (error) => {
      return Promise.reject(error);
    }
);

// 401 が返ったら一度だけトークンを作り直して送り直す（別の端末でログアウトさせられた、などのとき）。
axios.interceptors.response.use(
    (response) => response,
    async (error: AxiosError) => {
      const config = error.config as (InternalAxiosRequestConfig & { _atmRetried?: boolean }) | undefined;
      const path = apiPath(config?.url);
      if (error.response?.status !== 401 || !config || !path || config._atmRetried || isPublicAuthPath(path) || !getStoredToken()) {
        return Promise.reject(error);
      }
      config._atmRetried = true;
      const result = await refreshAccessToken();
      if ('token' in result) {
        setAuthHeader(config, result.token);
        return axios.request(config);
      }
      if (result.error === 'expired') {
        notifyExpired();
      }
      return Promise.reject(error);
    }
);

// JWTデコード用の型定義
// ユーザー ID・管理者フラグのクレーム名は表記ゆれ（sub / userID / user_id など）をすべて受け付ける。
interface DecodedToken {
  sub?: string;
  userID?: string;
  user_id?: string;
  exp: number;
  isAdmin?: boolean;
  is_admin?: boolean;
}

/**
 * 認証状態を管理するプロバイダー。localStorage のトークンからユーザー情報を読み込み、
 * login / logout / updateUser を提供する。useNavigate を使うため Router の内側に置く必要がある。
 */
export const AuthProvider = ({ children }: { children: ReactNode }) => {
  // 初期値は localStorage に保存済みのトークン
  const [token, setToken] = useState<string | null>(getStoredToken());
  const [user, setUser] = useState<User | null>(null);
  const [isLoading, setIsLoading] = useState(true);
  const [mustChange, setMustChange] = useState(mustChangePassword());
  // ログインが切れたときに出すお知らせ
  const [expiredNotice, setExpiredNotice] = useState(false);
  const navigate = useNavigate();
  const location = useLocation();
  // navigate はページを移るたびに作り直されるので、ユーザー情報の読み込みのきっかけにしないよう ref で持つ
  const navigateRef = useRef(navigate);
  useEffect(() => {
    navigateRef.current = navigate;
  }, [navigate]);

  // サーバーに問い合わせずにローカルの認証状態だけを破棄する
  const clearSession = useCallback(() => {
    clearStoredToken();
    setMustChangePassword(false);
    delete axios.defaults.headers.common['Authorization'];
    setToken(null);
    setUser(null);
  }, []);

  // 仮パスワードの状態（ログイン・パスワード変更・更新で変わる）を追う
  useEffect(() => {
    const onChange = () => setMustChange(mustChangePassword());
    window.addEventListener(MUST_CHANGE_EVENT, onChange);
    return () => window.removeEventListener(MUST_CHANGE_EVENT, onChange);
  }, []);

  // ログアウト API でサーバー側のセッション（更新用 Cookie）とトークンを無効化し（失敗しても続行）、
  // ローカルの認証状態を破棄してログイン画面へ遷移する。トークンが切れていても Cookie でログアウトできる。
  const logout = useCallback(async () => {
    // 自分からログアウトした：次の「ログイン」では、ID 鯖でも黙って入らずログイン画面を出す（どのログアウトの道でも。
    // Docs/AuroraLoginIdServer.md 1.5.1。期限切れは別の道なので付けない）
    markLoggedOut();
    try {
      await fetch('/api/auth/logout', {
        method: 'POST',
        credentials: 'same-origin',
        headers: getStoredToken() ? { Authorization: `Bearer ${getStoredToken()}` } : {},
      });
    } catch (error) {
      console.error('Logout API call failed:', error);
    }
    clearSession();
    // loggedOut：ID 鯖へ黙って移らない印（IdRedirectLogin）
    navigate('/login', { replace: true, state: { loggedOut: true } });
  }, [navigate, clearSession]);

  // 更新もできず、ログインが切れたとき（別の端末からログアウトさせられた、パスワードが変わった、など）
  useEffect(() => {
    const onExpired = () => {
      if (getStoredToken()) {
        clearSession();
        setExpiredNotice(true);
        navigateRef.current('/login', { replace: true });
      }
    };
    window.addEventListener(SESSION_EXPIRED_EVENT, onExpired);
    return () => window.removeEventListener(SESSION_EXPIRED_EVENT, onExpired);
  }, [clearSession]);

  // 別のタブでログアウト・ログインしたとき、このタブも合わせる
  // （トークンの更新だけなら何もしない。各リクエストが localStorage を読み直す）
  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key !== 'token' && e.key !== null) return;
      const next = getStoredToken();
      setToken((prev) => {
        if (!next) return null;
        if (!prev) return next;
        // 別のユーザーでログインし直された
        try {
          const a = jwtDecode<DecodedToken>(prev);
          const b = jwtDecode<DecodedToken>(next);
          if ((a.sub || a.userID || a.user_id) !== (b.sub || b.userID || b.user_id)) return next;
        } catch {
          return next;
        }
        return prev;
      });
      if (!next) {
        setUser(null);
        delete axios.defaults.headers.common['Authorization'];
      }
      setMustChange(mustChangePassword());
    };
    window.addEventListener('storage', onStorage);
    return () => window.removeEventListener('storage', onStorage);
  }, []);

  // 仮パスワードでログインしているあいだは、パスワードを変える画面へ案内する
  useEffect(() => {
    if (token && mustChange && location.pathname !== '/settings/security') {
      navigate('/settings/security?force=1', { replace: true });
    }
  }, [token, mustChange, location.pathname, navigate]);

  // 初回プロフィール設定が済んでいなければ編集画面へ（パスワードの変更が先）
  useEffect(() => {
    if (user?.status === 'pending' && !mustChange) {
      navigateRef.current('/edit-profile', { replace: true });
    }
  }, [user?.status, mustChange]);

  // トークンが変わるたび（起動時・login 後・セッション破棄後）にユーザー情報を読み込み直す。
  useEffect(() => {
    // 保存済みトークンを確認し、プロフィールと認証情報を取得して user を組み立てる。
    const loadUser = async () => {
      let storedToken = getStoredToken();

      // トークンが無ければ未ログインとして終了する
      if (!storedToken) {
        setUser(null);
        setIsLoading(false);
        return;
      }

      try {
        // 切れていたら、更新用 Cookie で作り直す。作り直せなければログインし直してもらう
        if (tokenExpiresSoon(storedToken, 0)) {
          const result = await refreshAccessToken();
          if ('token' in result) {
            storedToken = result.token;
          } else if (result.error === 'expired') {
            console.warn('[AuthProvider] Session expired');
            clearSession();
            setExpiredNotice(true);
            navigateRef.current('/login', { replace: true });
            setIsLoading(false);
            return;
          }
          // 通信できなかったときは、ログイン状態のまま続ける（各 API が 401 になれば、そこで作り直す）
        }

        // デフォルトヘッダーの同期セット
        axios.defaults.headers.common['Authorization'] = `Bearer ${storedToken}`;

        const decoded: DecodedToken = jwtDecode(storedToken);

        // JWTからのuserID取得 (sub, userID, user_id の優先順位でパース)
        const currentUserID = decoded.sub || decoded.userID || decoded.user_id || '';

        // プロフィール（/api/profile/me）と、認証方式 provider を持つ auth-db の情報（/api/auth/me）を並行取得する。
        // /api/auth/me は 401（トークン無効）のときだけ失敗扱いにし、それ以外の失敗では provider 不明のまま続行する。
        // プロフィールが 404 のとき（ID 鯖には profile-service が無い。Docs/AuroraLoginIdServer.md 1.4）は、/api/auth/me の名前で続ける
        const [profileRes, authMe] = await Promise.all([
          axios.get('/api/profile/me').catch((err: unknown) => {
            if (axios.isAxiosError(err) && err.response?.status === 404) return null;
            throw err;
          }),
          axios
            .get<{ provider?: string; username?: string | null; home?: AuthHome | null; aurora_can_approve?: boolean }>('/api/auth/me')
            .then((res) => res.data)
            .catch((err: unknown) => {
              if (axios.isAxiosError(err) && err.response?.status === 401) throw err;
              console.warn('[AuthProvider] Failed to load auth info (provider):', err);
              return null;
            }),
        ]);
        if (!profileRes && !authMe) throw new Error('no user info');
        const profile = profileRes?.data ?? { username: authMe?.username ?? '' };

        // ユーザー ID はプロフィールの id を優先し、管理者フラグは JWT のクレームから取る
        const currentUser: User = {
          userID: profile.id || currentUserID,
          username: profile.username,
          isAdmin: !!(decoded.isAdmin || decoded.is_admin),
          iconUrl: profile.icon_url,
          provider: authMe?.provider,
          home: authMe?.home ?? null,
          auroraCanApprove: !!authMe?.aurora_can_approve,
          status: profile.status,
          bio: profile.bio,
          backgroundImageUrl: profile.background_image_url,
        };

        setUser(currentUser);
      } catch (error) {
        // 401 で、更新しても「ログインが要る」と分かったときは、interceptor が SESSION_EXPIRED_EVENT で破棄済み。
        // それ以外（サーバーが落ちている・一時的な失敗）ではログイン状態を維持し、JWT の情報でユーザーを構成する
        if (!getStoredToken()) {
          console.warn('[AuthProvider] Session ended while loading user:', error);
        } else {
          console.error('[AuthProvider] Failed to load profile:', error);
          try {
            const decoded: DecodedToken & { username?: string } = jwtDecode(storedToken);
            setUser({
              userID: decoded.sub || decoded.userID || decoded.user_id || '',
              username: decoded.username || '',
              isAdmin: !!(decoded.isAdmin || decoded.is_admin),
            });
          } catch {
            clearSession();
          }
        }
      } finally {
        setIsLoading(false);
      }
    };

    loadUser();
  }, [token, clearSession]);

  // 新しいトークンを保存してヘッダーに設定する（更新用 Cookie はログイン API のレスポンスで付いている）。
  // token の変更で上の useEffect が再実行され、ユーザー情報が読み込まれる。
  const login = useCallback((newToken: string) => {
    storeToken(newToken);
    setExpiredNotice(false);
    axios.defaults.headers.common['Authorization'] = `Bearer ${newToken}`;
    setToken(newToken);
  }, []);

  // プロフィール編集後などに、ユーザー情報の一部だけを更新する（未ログイン時は何もしない）。
  const updateUser = useCallback((newUserData: Partial<User>) => {
    setUser((prevUser) => (prevUser ? { ...prevUser, ...newUserData } : null));
  }, []);

  // 初回の読み込みが終わるまでは子要素（アプリ全体）を描画しない。
  if (isLoading) {
    return <div>Loading...</div>;
  }

  return (
      <AuthContext.Provider value={{ isAuthenticated: !!token, isLoading, user, token, login, logout, updateUser }}>
        {children}
        <Snackbar
          open={expiredNotice}
          autoHideDuration={8000}
          onClose={(_, reason) => reason !== 'clickaway' && setExpiredNotice(false)}
          anchorOrigin={{ vertical: 'bottom', horizontal: 'center' }}
        >
          <Alert severity="info" variant="filled" onClose={() => setExpiredNotice(false)}>
            ログインの有効期限が切れたか、別の端末からログアウトされました。もう一度ログインしてください。
          </Alert>
        </Snackbar>
      </AuthContext.Provider>
  );
};

// 認証コンテキストを取得するフック。AuthProvider の外で呼ぶと例外を投げる。
export const useAuth = () => {
  const context = useContext(AuthContext);
  if (context === undefined) {
    throw new Error('useAuth must be used within an AuthProvider');
  }
  return context;
};
