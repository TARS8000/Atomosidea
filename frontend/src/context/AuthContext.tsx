import { createContext, useState, useContext, useEffect, ReactNode, useCallback } from 'react';
import { jwtDecode } from 'jwt-decode';
import axios, { AxiosError, InternalAxiosRequestConfig } from 'axios';
import { useLocation, useNavigate } from 'react-router-dom';
import {
  SESSION_EXPIRED_EVENT,
  getStoredToken,
  mustChangePassword,
  refreshAccessToken,
  setMustChangePassword,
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

// 更新しなくてよい（ログイン前・ログアウト・更新そのもの）API。ここへの 401 は「ログインが切れた」ではない
const isPublicAuthUrl = (url?: string): boolean =>
  !!url && /^\/api\/auth\/(login|login\/mfa|register|refresh|logout|config|oauth\/exchange)$/.test(url.split('?')[0]);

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

// ★ Axios Interceptor: リクエスト送信時に確実に Authorization ヘッダーを付与
// localStorage のトークンをリクエストごとに読み直して付与する。
// そのため、呼び出し側で個別に指定した Authorization ヘッダーもこの値で上書きされる。
// トークンが切れかけていたら、送る前に更新用 Cookie で作り直す（api/session.ts）。
axios.interceptors.request.use(
    async (config) => {
      let token = getStoredToken();
      if (token && !isPublicAuthUrl(config.url) && tokenExpiresSoon(token)) {
        const result = await refreshAccessToken();
        if ('token' in result) {
          token = result.token;
        } else if (result.error === 'expired') {
          notifyExpired();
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
      if (error.response?.status !== 401 || !config || config._atmRetried || isPublicAuthUrl(config.url) || !getStoredToken()) {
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
  const navigate = useNavigate();
  const location = useLocation();

  // サーバーに問い合わせずにローカルの認証状態だけを破棄する
  const clearSession = useCallback(() => {
    localStorage.removeItem('token');
    setMustChangePassword(false);
    delete axios.defaults.headers.common['Authorization'];
    setToken(null);
    setUser(null);
  }, []);

  // ログアウト API でサーバー側のセッション（更新用 Cookie）とトークンを無効化し（失敗しても続行）、
  // ローカルの認証状態を破棄してログイン画面へ遷移する。トークンが切れていても Cookie でログアウトできる。
  const logout = useCallback(async () => {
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
    navigate('/login', { replace: true });
  }, [navigate, clearSession]);

  // 更新もできず、ログインが切れたとき（別の端末からログアウトさせられた、パスワードが変わった、など）
  useEffect(() => {
    const onExpired = () => {
      if (getStoredToken()) {
        clearSession();
      }
    };
    window.addEventListener(SESSION_EXPIRED_EVENT, onExpired);
    return () => window.removeEventListener(SESSION_EXPIRED_EVENT, onExpired);
  }, [clearSession]);

  // 仮パスワードでログインしているあいだは、パスワードを変える画面へ案内する
  useEffect(() => {
    if (token && mustChangePassword() && location.pathname !== '/settings/security') {
      navigate('/settings/security?force=1', { replace: true });
    }
  }, [token, location.pathname, navigate]);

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
            navigate('/login', { replace: true });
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
        const [profileRes, authMe] = await Promise.all([
          axios.get('/api/profile/me'),
          axios
            .get<{ provider?: string }>('/api/auth/me')
            .then((res) => res.data)
            .catch((err: unknown) => {
              if (axios.isAxiosError(err) && err.response?.status === 401) throw err;
              console.warn('[AuthProvider] Failed to load auth info (provider):', err);
              return null;
            }),
        ]);
        const profile = profileRes.data;

        // ユーザー ID はプロフィールの id を優先し、管理者フラグは JWT のクレームから取る
        const currentUser: User = {
          userID: profile.id || currentUserID,
          username: profile.username,
          isAdmin: !!(decoded.isAdmin || decoded.is_admin),
          iconUrl: profile.icon_url,
          provider: authMe?.provider,
          status: profile.status,
          bio: profile.bio,
          backgroundImageUrl: profile.background_image_url,
        };

        setUser(currentUser);

        // 初回プロフィール設定が完了していない場合は編集画面へ（パスワードの変更が先）
        if (currentUser.status === 'pending' && !mustChangePassword()) {
          navigate('/edit-profile', { replace: true });
        }
      } catch (error) {
        // トークン自体が無効（401）な場合のみセッションを破棄する。
        // プロフィール取得の一時的な失敗等ではログイン状態を維持し、JWT の情報でユーザーを構成する
        if (axios.isAxiosError(error) && error.response?.status === 401) {
          console.error('[AuthProvider] Token rejected by server:', error);
          clearSession();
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
  }, [token, clearSession, navigate]);

  // 新しいトークンを保存してヘッダーに設定する（更新用 Cookie はログイン API のレスポンスで付いている）。
  // token の変更で上の useEffect が再実行され、ユーザー情報が読み込まれる。
  const login = useCallback((newToken: string) => {
    localStorage.setItem('token', newToken);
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
      </AuthContext.Provider>
  );
};

// 認証コンテキストを取得するフック。AuthProvider の外で呼ぶと例外を投げる。
// eslint-disable-next-line react-refresh/only-export-components
export const useAuth = () => {
  const context = useContext(AuthContext);
  if (context === undefined) {
    throw new Error('useAuth must be used within an AuthProvider');
  }
  return context;
};
