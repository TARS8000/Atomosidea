import { useEffect, useState } from 'react';
import axios from 'axios';

/**
 * GET /api/auth/config（ログイン不要）。画面の出し分けに使う。
 * local_login が admin_only の鯖（作品鯖を ID 鯖に任せた鯖。Docs/AuroraLoginIdServer.md 1.2）では、
 * ログイン画面は「ID 鯖でログイン」を大きく出し、パスワードのログインは「管理者のログイン」の小さいリンクの先にする。
 */
export interface AuthConfig {
  local_registration: boolean;
  google_login: boolean;
  mfa_available?: boolean;
  aurora_login?: { enabled: boolean; home: boolean };
  /** 古い auth-service は返さない（そのときは all と同じ） */
  local_login?: 'all' | 'admin_only';
  /** ID 鯖のノード ID（無ければ空） */
  default_home?: string;
  /** false なら管理者コードの登録も止めている（ADMIN_REGISTRATION_DISABLED） */
  admin_registration?: boolean;
  /** "id" なら ID 鯖（作品を置かない。作品の画面・メニューを出さない。Docs/AuroraLoginIdServer.md 1.4）。古い auth-service は返さない（work と同じ） */
  site_role?: 'id' | 'work';
  /** false なら知らない Google の人を作らない（GOOGLE_CREATE_ACCOUNTS） */
  google_create?: boolean;
}

let cached: Promise<AuthConfig> | null = null;

/** 設定を 1 回だけ読む（失敗したら次に呼ばれたときに読み直す）。 */
export const fetchAuthConfig = (): Promise<AuthConfig> => {
  if (!cached) {
    cached = axios
      .get<AuthConfig>('/api/auth/config')
      .then((r) => r.data)
      .catch((err) => {
        cached = null;
        throw err;
      });
  }
  return cached;
};

export const isIdServer = (c: AuthConfig | null | undefined): boolean => c?.site_role === 'id';

export const isAdminOnly = (c: AuthConfig | null | undefined): boolean => c?.local_login === 'admin_only';

/** 設定を読む。読めないあいだは null、読めなかったら fallback。 */
export const useAuthConfig = (fallback: AuthConfig = { local_registration: false, google_login: true }): AuthConfig | null => {
  const [config, setConfig] = useState<AuthConfig | null>(null);
  useEffect(() => {
    let alive = true;
    fetchAuthConfig()
      .then((c) => alive && setConfig(c))
      .catch(() => alive && setConfig(fallback));
    return () => {
      alive = false;
    };
    // fallback は最初の値だけ使う
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  return config;
};
