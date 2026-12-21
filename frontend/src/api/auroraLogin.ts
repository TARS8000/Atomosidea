import axios from 'axios';

/**
 * 共通ログイン（Aurora-Link のホーム鯖で承認する方式。Docs/AuroraLogin.md）の API。
 *  - 入る側（鯖B）：homes → start → poll（2 秒ごと）→ done でログイン
 *  - ホーム鯖（鯖A）：approve/lookup → approve、許可した鯖の一覧・取り消し
 *  - 管理者（鯖B）：ひもづいたアカウント・鍵の控え・記録
 */

export interface AuroraHome {
  node_id: string;
  node_id_display: string;
  name: string;
  online: boolean;
}

export interface AuroraStartResult {
  code: string;
  expires_in: number;
  home_name: string;
  home_node_id_display: string;
  home_url?: string;
}

export type AuroraPollResult =
  | { state: 'pending' }
  | { state: 'denied' }
  | { state: 'done'; token: string; must_change_password: boolean };

export interface AuroraApproveLookup {
  node_id: string;
  node_id_display: string;
  name: string;
  requested_at: number;
  already_granted: boolean;
  reauth_required: boolean;
}

export interface AuroraGrant {
  id: string;
  node_id: string;
  node_id_display: string;
  name: string;
  created_at: number;
  last_used_at: number;
}

export interface AuroraLinkedAccount {
  id: string;
  username: string;
  home_node_id: string;
  home_node_id_display: string;
  home_name: string;
  created_at: number;
  last_login_at: number;
  home_state: string;
  status: string;
  /** ホーム鯖でのその人の UUID（鯖A の元の管理者に、だれかを確かめてもらうとき） */
  home_user_id: string;
  /** 今「ふつうのアカウントに切り替える」（救済）ができるか */
  rescue_ok: boolean;
  /** できない理由（rescued・not_aurora・admin・not_active・moved・watch_stale・home_quarantined・home_recent） */
  rescue_problem?: string;
  /** 救済した記録 */
  rescue?: { at: number; login_id: string; note: string; old_username: string; by: string };
}

/** ホーム鯖ごとの「最後に届いた時刻」（救済の条件。Docs/AuroraLoginMove.md 7.1） */
export interface AuroraHomeWatch {
  node_id: string;
  last_ok_at?: number;
  removed_at?: number;
  blocked_at?: number;
  watch_started_at: number;
  rescue_ready: boolean;
  rescue_ready_at: number;
  /** この鯖の見回り（edge の一覧を 1 分ごとに読む）が 5 分より長く成功していない。そのあいだは救済できない（鯖B 全体で同じ値） */
  watch_stale: boolean;
  /** 見回りが最後に成功した時刻 */
  watch_last_seen_at?: number;
  /** 見回りが失敗している理由（文。回線が切れている・孤立・edge に届かない など） */
  watch_fail_reason?: string;
  /** 止まっていた見回りが戻った時刻（ここから日数を数え直す） */
  watch_resumed_at?: number;
  /** edge が自動で隔離している（通報・相手の孤立化など。管理者の操作でない）。そのあいだは救済できず、日数も数えない */
  auto_quarantined: boolean;
  /** 自動の隔離の始まり（edge が隔離した時刻） */
  quarantined_at?: number;
  /** 自動の隔離のきっかけ（文） */
  quarantine_kind?: string;
  /** 自動の隔離が解けた時刻（ここから数える） */
  released_at?: number;
}

export interface AuroraRescueResult {
  temp_password: string;
  login_id: string;
  username: string;
  warning?: string;
}

export interface AuroraPeerKey {
  node_id: string;
  node_id_display: string;
  kid: string;
  kid_display: string;
  pinned_at: number;
  pending_kid?: string;
  pending_kid_display?: string;
  pending_seen_at?: number;
}

export interface AuroraLoginEvent {
  id: number;
  at: number;
  kind: string;
  peer_node_id: string;
  peer_node_id_display?: string;
  user_id?: string;
  username?: string;
  detail: string;
}

export interface AuroraLoginInfo {
  enabled: boolean;
  home: boolean;
  kid?: string;
  kid_display?: string;
  session_max_days: number;
  offline_grace_days: number;
  code_ttl_minutes: number;
  max_new_per_day: number;
  max_accounts: number;
  reauth_after_minutes: number;
}

/** サーバーの日本語の誤り（無ければ fallback）。 */
export const loginErrorText = (err: unknown, fallback = '処理に失敗しました。'): string => {
  if (axios.isAxiosError(err)) {
    const msg = (err.response?.data as { error?: string } | undefined)?.error;
    if (msg) return msg;
    if (!err.response) return '通信できませんでした。電波の良いところでもう一度お試しください。';
  }
  return fallback;
};

export const auroraLoginApi = {
  homes: async (): Promise<{ enabled: boolean; homes: AuroraHome[]; unavailable?: boolean }> =>
    (await axios.get('/api/auth/aurora/homes')).data,
  start: async (home: string): Promise<AuroraStartResult> => (await axios.post('/api/auth/aurora/start', { home })).data,
  poll: async (): Promise<AuroraPollResult> => (await axios.post('/api/auth/aurora/poll')).data,
  cancel: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/cancel');
  },

  lookup: async (code: string): Promise<AuroraApproveLookup> => (await axios.post('/api/auth/aurora/approve/lookup', { code })).data,
  approve: async (body: { code: string; decision: 'allow' | 'deny'; password?: string; mfa_code?: string }) =>
    (await axios.post<{ state: string; name?: string }>('/api/auth/aurora/approve', body)).data,
  grants: async (): Promise<{ enabled: boolean; grants: AuroraGrant[] }> => (await axios.get('/api/auth/aurora/grants')).data,
  revokeGrant: async (id: string): Promise<void> => {
    await axios.delete(`/api/auth/aurora/grants/${encodeURIComponent(id)}`);
  },
};

export const auroraLoginAdminApi = {
  info: async (): Promise<AuroraLoginInfo> => (await axios.get('/api/auth/admin/aurora/info')).data,
  accounts: async (): Promise<{
    accounts: AuroraLinkedAccount[];
    blocked_homes: string[];
    homes?: AuroraHomeWatch[];
    rescue_wait_days?: number;
  }> => (await axios.get('/api/auth/admin/aurora/accounts')).data,
  rescue: async (
    id: string,
    body: { login_id: string; note: string; confirm_name: string; admin_password: string; admin_code: string },
  ): Promise<AuroraRescueResult> =>
    (await axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/rescue`, body)).data,
  suspend: async (id: string) => axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/suspend`),
  resume: async (id: string) => axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/resume`),
  remove: async (id: string) => axios.delete(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}`),
  blockHome: async (node: string, block: boolean) =>
    axios.post(`/api/auth/admin/aurora/homes/${encodeURIComponent(node)}/${block ? 'block' : 'unblock'}`),
  keys: async (): Promise<{ keys: AuroraPeerKey[] }> => (await axios.get('/api/auth/admin/aurora/keys')).data,
  acceptKey: async (node: string, kid: string) => axios.post(`/api/auth/admin/aurora/keys/${encodeURIComponent(node)}/accept`, { kid }),
  audit: async (limit = 100): Promise<{ events: AuroraLoginEvent[] }> =>
    (await axios.get('/api/auth/admin/aurora/audit', { params: { limit } })).data,
};

/** 記録の種類の日本語（管理画面）。 */
export const LOGIN_EVENT_LABELS: Record<string, string> = {
  request_started: 'ログインの要求を送った',
  request_failed: '要求を送れなかった',
  request_denied: '本人が拒否した',
  request_received: 'ログインの要求を受けた',
  request_limited: '要求が多すぎて断った',
  code_failed: 'コードの間違い',
  code_lockout_site: 'コードの間違いが多く入力を止めた',
  approved: '許可した',
  denied: '拒否した',
  grant_revoked: '許可を取り消した',
  assertion_rejected: '証明を断った',
  assertion_admin: '管理者の証明を断った',
  key_pinned: '相手の鍵を控えた',
  key_changed: '相手の鍵が変わった',
  key_accepted: '新しい鍵を認めた',
  account_created: 'アカウントを作った',
  login: 'ログインした',
  login_refused: 'ログインを断った',
  session_revoked: 'ログインを切った',
  home_ended_sessions: 'つながりを切ったので、その鯖の人のログインを切った',
  account_suspended: 'アカウントを止めた',
  account_resumed: 'アカウントを戻した',
  account_deleted: 'アカウントを消した',
  account_rescued: 'ふつうのアカウントに切り替えた（救済）',
  home_blocked: 'その鯖からのログインを止めた',
  home_unblocked: 'その鯖からのログインを戻した',
  new_account_limit: '新しいアカウントの上限',
};
