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
  /** 既定のホーム（ID 鯖。AURORA_LOGIN_DEFAULT_HOME）。いちばん上に来る */
  default?: boolean;
}

export interface AuroraStartResult {
  /** 'code'（コードを打つ形）。古い auth-service は返さない */
  mode?: 'code';
  code: string;
  expires_in: number;
  home_name: string;
  home_node_id_display: string;
  home_url?: string;
}

/** 飛んで戻る形の始まり：url（ID 鯖の画面。行きの値はフラグメント）へ移る */
export interface AuroraRedirectStart {
  mode: 'redirect';
  url: string;
  expires_in: number;
  home_name: string;
}

export type AuroraFinishResult =
  | { state: 'pending' }
  | { state: 'done'; token: string; must_change_password: boolean; return_to?: string };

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
  /** 'move' なら引っ越しの要求（Docs/AuroraLoginMove.md 4.5）、'add_home' ならホームを増やす要求（Docs/AuroraLoginMultiHome.md 3.7）。無ければふつうのログイン */
  purpose?: 'login' | 'move' | 'add_home';
  /** 引っ越し：今許可している鯖（引っ越しが決まるとログインが切れる） */
  grants?: { node_id_display: string; name: string; same_as_destination: boolean }[];
  delay_hours?: number;
  confirm_word?: string;
  /** ふつうのログイン：組に入っている人が、古い版の鯖を許可しようとしている（別のアカウントになる。3.6） */
  old_version?: { partner_name: string };
}

/** ホームを増やす（Docs/AuroraLoginMultiHome.md 3 章）。この鯖の組の行（鯖A は approver、鯖C は starter） */
export interface AuroraHomeLink {
  id: number;
  role: 'approver' | 'starter';
  state: 'requested' | 'expired' | 'waiting' | 'done' | 'cancelled' | 'failed' | 'denied' | 'left' | 'peer_left' | 'ended';
  peer_name: string;
  peer_node_id_display: string;
  requested_at: number;
  effective_at?: number;
  /** 相手が予約を受け取った（鯖A。受け取らないまま決まる時刻になると取り消す） */
  acked: boolean;
  /** 両方の証明がそろった */
  paired?: boolean;
  done_at?: number;
  cancelled_at?: number;
  cancelled_by?: string;
  last_ok_at?: number;
  /** 相手の答え（not_found は相手に組の記録が無い） */
  peer_state: string;
  /** 相手のアカウント（gone 消された・revoked 止められた） */
  peer_account: string;
  /** 本人が相手の鯖で許可している鯖と、この鯖とのつながり */
  peers: AuroraMovePeer[];
  /** 組が終わった時刻（left 外した・peer_left 相手が外した・ended 終えた） */
  left_at?: number;
  /** 前の組のころ相手で許可していて、この鯖からまだ入り直していない鯖（peer_left・ended） */
  reenter?: string[];
  /** 相手に 30 日届かないので、組を終えられる（Docs/AuroraLoginMultiHome.md 6.2） */
  can_end?: boolean;
  /** ended の行を終えたのは（self 本人・peer 相手） */
  ended_by?: string;
}

/** [この鯖をホームから外す] の前の確かめ（5.1） */
export interface AuroraHomeLeaveCheck {
  peer_name: string;
  /** 相手に今の状態を聞けた */
  peer_reached: boolean;
  /** 相手がもう外している（外せない） */
  peer_left: boolean;
  /** 「相手を外す」を頼む鯖（この鯖で許可している鯖） */
  ask_servers: string[];
  /** 相手からまだ入っていない鯖 */
  not_entered: string[];
}

/** 鯖B の管理者：ある鯖の証明で足したホーム（5.3） */
export interface AuroraAddedViaHome {
  account_id: string;
  username: string;
  node_id: string;
  node_id_display: string;
  name: string;
  user_id: string;
  state: string;
  added_at: number;
}

export interface AuroraHomeLinkStatus {
  enabled: boolean;
  delay_hours: number;
  sources: AuroraHome[];
  unavailable?: boolean;
  link?: AuroraHomeLink;
  /** 終わった要求・予約（7 日以内） */
  last?: AuroraHomeLink;
  can_start?: boolean;
  start_problem?: string;
}

/** 管理者：この鯖の増やす予約と組 */
export interface AuroraAdminHomeLink {
  id: number;
  user_id: string;
  username: string;
  role: 'approver' | 'starter';
  peer_name: string;
  peer_node_id_display: string;
  requested_at: number;
  effective_at: number | null;
  state: string;
  cancelled_at: number | null;
  cancelled_by: string;
  done_at: number | null;
  paired_at: number | null;
  acked: boolean;
  peer_state: string;
}

/** 引っ越し（Docs/AuroraLoginMove.md 4 章）。out はこの鯖からの、in はこの鯖への引っ越し */
export interface AuroraMoveOut {
  state: 'waiting' | 'done';
  id?: string;
  to_name: string;
  to_node_id_display: string;
  effective_at?: number;
  requested_at?: number;
  done_at?: number;
  /** 引っ越し先が予約を受け取った（受け取らないまま決まる日になると取り消す） */
  acked?: boolean;
}

export interface AuroraMovePeer {
  node_id_display: string;
  name: string;
  connected: boolean;
  self: boolean;
}

export interface AuroraMoveIn {
  state: 'requested' | 'waiting' | 'done' | 'denied' | 'expired' | 'cancelled' | 'failed';
  from_name: string;
  from_node_id_display: string;
  requested_at: number;
  effective_at?: number;
  done_at?: number;
  request_expires_at?: number;
  peers: AuroraMovePeer[];
}

export interface AuroraMoveStatus {
  enabled: boolean;
  delay_hours: number;
  sources: AuroraHome[];
  unavailable?: boolean;
  out?: AuroraMoveOut;
  in?: AuroraMoveIn;
  can_start?: boolean;
  start_problem?: string;
  /** この鯖が閉じる予定（Docs/AuroraLoginMove.md 6.4 の 2）：許可を出している鯖の数と、引っ越しの状態 */
  closing?: AuroraClosingSummary;
}

/** この鯖が閉じる予定のときの、本人の状態（セキュリティ設定） */
export interface AuroraClosingSummary {
  at: number;
  message: string;
  grants: number;
  move_state: 'none' | 'waiting' | 'done';
  /** 閉じる日が近く、新しい引っ越しの予約を受けていない */
  moves_closed: boolean;
}

/** GET /api/auth/site-notice（ログインしていなくても読める）：閉鎖の予告と、入れなくなったときの連絡先 */
export interface SiteNotice {
  closing?: { at: number; message: string };
  contact: string;
}

/** 管理画面の「この鯖を閉じる予定」（6.4 の 1・5・6） */
export interface SiteClosingAdmin {
  closing?: { at: number; message: string; set_at: number };
  moves_closed?: boolean;
  stats: { moves_done: number; moves_waiting: number; moves_unfetched: number; granted_not_moved: number };
  min_date: string;
  recommend_date: string;
  delay_hours: number;
  contact: string;
}

export interface AuroraMoveStart {
  code: string;
  expires_in: number;
  from_name: string;
  from_node_id_display: string;
  from_url?: string;
}

/** /api/auth/me の aurora_move（帯に出す知らせ） */
export interface AuroraMoveNotices {
  moving_out?: { to_name: string; effective_at: number; acked?: boolean };
  home_moving?: { to_name: string; at: number };
  relinked?: { id: number; from_name: string; to_name: string };
  /** 同じ人のアカウントが 2 つ以上あり、どれを使うか選んでほしい（Docs/AuroraLoginMove.md 4.9 の 4） */
  choice?: { count: number };
  /** ホーム鯖が閉じる予定（6.4 の 3。鯖B） */
  home_closing?: { home_name: string; at: number };
  /** この鯖のアカウントに、ホームを足す予約がある（鯖A・鯖C。Docs/AuroraLoginMultiHome.md 3.7） */
  adding_home?: { peer_name: string; effective_at: number; acked: boolean };
  /** ホームが加わった（1 回だけ） */
  home_added?: { peer_name: string };
  /** ほかの鯖のアカウント：ホーム（home_name）で、to_name をホームに足す予約がある（鯖B。3.7） */
  home_adding?: { home_name: string; to_name: string; at: number };
  /** ほかの鯖のアカウント：このアカウントに、ホームが足された（1 回だけ。鯖B） */
  home_linked?: { name: string };
}

/** 止めた鯖を含む引っ越しで断った記録（Docs/AuroraLoginMultiHome.md 5.6） */
export interface AuroraMoveBlock {
  id: number;
  at: number;
  first_at: number;
  to_name: string;
  to_node_id_display: string;
  to_display: string;
  blocked: string[];
  /** 1・1b・2・3（M-0b の①〜③）、5（元のアカウントがもともと入れない） */
  kind: string;
  kind_text: string;
  verified: boolean;
  sources: number;
  can_relink: boolean;
  mid: string;
  account_id?: string;
  account_username?: string;
  from_name?: string;
  from_node_id_display?: string;
  relinked_at?: number;
  relink_note?: string;
}

/** ほかの鯖のアカウント（鯖B）のホーム 1 つ（Docs/AuroraLoginMultiHome.md 3.7） */
export interface AuroraMyHome {
  name: string;
  node_id_display: string;
  state: 'ok' | 'left' | 'cut';
  note: string;
  display: boolean;
  current: boolean;
  added_at: number;
  last_login_at?: number;
}

/** 選ぶ画面のアカウント 1 つ */
export interface AuroraChoiceAccount {
  id: string;
  username: string;
  home_name: string;
  home_node_id_display: string;
  created_at: number;
  last_login_at: number;
}

/** 管理者：この鯖からの引っ越し */
export interface AuroraAdminMove {
  id: string;
  user_id: string;
  username: string;
  to_node_id_display: string;
  to_name: string;
  requested_at: number;
  effective_at: number;
  state: 'waiting' | 'done' | 'cancelled';
  cancelled_at: number | null;
  cancelled_by: string;
  done_at: number | null;
  fetched_at: number | null;
  acked_at: number | null;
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
  /** 引っ越した人（home_state moved）の引っ越し先。registered は、この鯖のログイン共有の相手に置かれているか */
  moved_to?: { node_id: string; node_id_display: string; name: string; registered: boolean; known: boolean };
  /** 救済した記録 */
  rescue?: { at: number; login_id: string; note: string; old_username: string; by: string };
  /** いちばん新しい付け替え（引っ越し）。「付け替えを戻す」に使う（Docs/AuroraLoginMove.md 6.5） */
  relink?: {
    id: number;
    from_name: string;
    from_node_id_display: string;
    old_username: string;
    at: number;
    by_choice?: boolean;
    choice_prev_username?: string;
  };
  /** 本人がもう一方のアカウントを選んだため止めた（4.9 の 4） */
  superseded?: { at: number; kept_id: string; kept_username: string; kept_created_at?: number };
  /** 選んだ結果に入っている（「選び直させる」が使える） */
  choice_resettable?: boolean;
  /** 本人がまだ選んでいない */
  choice_pending?: boolean;
  /** 入口のホーム（ホームの表の行。表示のホームが先。Docs/AuroraLoginMultiHome.md 4.1） */
  homes?: AuroraAccountHome[];
  /** まだ入ってきていないホーム（待ちの行）。counted は救済の入口に数えるか */
  pending_homes?: {
    node_id: string;
    node_id_display: string;
    name: string;
    user_id: string;
    added_at: number;
    added_via: string;
    added_via_display: string;
    counted: boolean;
    rescue_ready?: boolean;
  }[];
  /** 救済を断ったホーム（ホームが 2 つ以上のとき） */
  rescue_problem_home?: string;
  /** 入口が全部外れている（救済は、いちばん遅く外した日から数える） */
  no_entrance?: boolean;
  rescue_ready_at?: number;
}

/** アカウントのホーム 1 つ（state：ok 入口・left 本人が外した・cut この鯖の管理者が外した） */
export interface AuroraAccountHome {
  node_id: string;
  node_id_display: string;
  name: string;
  user_id: string;
  state: 'ok' | 'left' | 'cut';
  /** ホームの答え（gone・revoked・moved） */
  note: string;
  display: boolean;
  added_by: string;
  added_at: number;
  added_via?: string;
  added_via_display?: string;
  last_login_at?: number;
  left_at?: number;
  cut_at?: number;
  cut_note?: string;
  rescue_ready?: boolean;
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
  /**
   * 最後に成功した見回りが何で見張っていたか（鯖B 全体で同じ値）。peer：Aurora-Link の相手との握手。
   * net：相手が 1 つだけで、その相手と握手できていないが、この鯖がインターネットに届いている（I5 の 2。オーナー決定 2026-12-25）
   */
  watch_mode?: 'peer' | 'net';
  /** インターネットで見張るのが使えるか（AURORA_WATCH_NET_URLS が off でない）。古い auth-service は送らない */
  watch_net?: boolean;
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
  /** ホーム鯖が知らせてきた閉じる日（6.4 の 3） */
  closing_at?: number;
  /** そのホーム鯖から付け替え済みの人数 */
  closing_relinked?: number;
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

/** ID 鯖から入れる作品鯖（ログイン共有がオンの相手）。url は相手の画面（聞けなければ空） */
export interface AuroraSite {
  node_id: string;
  node_id_display: string;
  name: string;
  online: boolean;
  url: string;
  /** 手元の網の中でしか開けない鯖（NAT の後ろの PC など）。url は空 */
  local?: boolean;
}

export interface AuroraLoginInfo {
  enabled: boolean;
  home: boolean;
  /** all / admin_only（Docs/AuroraLoginIdServer.md 1.2。古い auth-service は返さない） */
  local_login?: 'all' | 'admin_only';
  /** 既定のホーム（ID 鯖）のノード ID（無ければ空） */
  default_home?: string;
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
  /**
   * ID 鯖のログイン画面へ飛んで戻る形で始める（Docs/AuroraLoginIdServer.md 1.5）。ID 鯖が古い・既定のホームでないときは、
   * サーバーがコードの形で答える（mode: 'code'）。
   */
  startRedirect: async (body: { home: string; return_to?: string; prompt?: 'login' | 'register' }): Promise<AuroraStartResult | AuroraRedirectStart> =>
    (await axios.post('/api/auth/aurora/start', { ...body, redirect: true })).data,
  /** ID 鯖から戻ったブラウザーが、戻りの値を渡してログインを受け取る（作品鯖） */
  finish: async (r: string): Promise<AuroraFinishResult> => (await axios.post('/api/auth/aurora/finish', { r })).data,
  /** ID 鯖：作品鯖から飛んできた人を、ログインしたまま作品鯖へ戻す（許可は自動） */
  continueTo: async (h: string): Promise<{ return_url: string; name: string }> => (await axios.post('/api/auth/aurora/continue', { h })).data,
  /** ID 鯖：行きの値がまだ生きているかだけを聞く（許可は書かない。ログアウトする前に確かめる） */
  continueLive: async (h: string): Promise<boolean> => {
    try {
      return !!(await axios.post('/api/auth/aurora/continue', { h, check: true })).data?.live;
    } catch (err) {
      if (axios.isAxiosError(err) && err.response?.status === 404) return false;
      throw err;
    }
  },
  poll: async (): Promise<AuroraPollResult> => (await axios.post('/api/auth/aurora/poll')).data,
  cancel: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/cancel');
  },

  lookup: async (code: string): Promise<AuroraApproveLookup> => (await axios.post('/api/auth/aurora/approve/lookup', { code })).data,
  approve: async (body: { code: string; decision: 'allow' | 'deny'; password?: string; mfa_code?: string; confirm?: string }) =>
    (await axios.post<{ state: string; name?: string; effective_at?: number }>('/api/auth/aurora/approve', body)).data,
  grants: async (): Promise<{ enabled: boolean; grants: AuroraGrant[] }> => (await axios.get('/api/auth/aurora/grants')).data,
  /** ID 鯖のトップの作品鯖の一覧（Docs/AuroraLoginIdServer.md 1.4。ID 鯖でなければ空） */
  sites: async (): Promise<{ enabled: boolean; sites: AuroraSite[]; unavailable?: boolean }> =>
    (await axios.get('/api/auth/aurora/sites')).data,
  revokeGrant: async (id: string): Promise<void> => {
    await axios.delete(`/api/auth/aurora/grants/${encodeURIComponent(id)}`);
  },

  // 引っ越し（Docs/AuroraLoginMove.md 4 章）
  moveStatus: async (): Promise<AuroraMoveStatus> => (await axios.get('/api/auth/aurora/move')).data,
  moveStart: async (from: string): Promise<AuroraMoveStart> => (await axios.post('/api/auth/aurora/move/start', { from })).data,
  movePoll: async (): Promise<{ state: string }> => (await axios.post('/api/auth/aurora/move/poll')).data,
  moveInCancel: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/move/in/cancel');
  },
  moveOutCancel: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/move/out/cancel');
  },
  relinkedSeen: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/relinked/seen');
  },

  // ホームを増やす（Docs/AuroraLoginMultiHome.md 3 章）
  homeLinkStatus: async (): Promise<AuroraHomeLinkStatus> => (await axios.get('/api/auth/aurora/home-link')).data,
  homeLinkStart: async (body: { from: string; password?: string; mfa_code?: string }): Promise<AuroraMoveStart> =>
    (await axios.post('/api/auth/aurora/home-link/start', body)).data,
  homeLinkPoll: async (): Promise<{ state: string }> => (await axios.post('/api/auth/aurora/home-link/poll')).data,
  homeLinkCancel: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/home-link/cancel');
  },
  homeLeaveCheck: async (): Promise<AuroraHomeLeaveCheck> => (await axios.get('/api/auth/aurora/home-link/leave')).data,
  homeLeave: async (body: { password?: string; mfa_code?: string; confirm: string; accept_unreachable: boolean }): Promise<void> => {
    await axios.post('/api/auth/aurora/home-link/leave', body);
  },
  homeEnd: async (body: { password?: string; mfa_code?: string; confirm: string }): Promise<void> => {
    await axios.post('/api/auth/aurora/home-link/end', body);
  },
  homeLinkSeen: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/home-link/seen');
  },
  myHomes: async (): Promise<{ homes: AuroraMyHome[]; pending: { name: string; node_id_display: string; added_at: number }[] }> =>
    (await axios.get('/api/auth/aurora/account-homes')).data,
  myHomesSeen: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/account-homes/seen');
  },

  // 同じ人のアカウントが 2 つ以上あるとき（4.9 の 4）
  choice: async (): Promise<{ current: AuroraChoiceAccount; others: AuroraChoiceAccount[] }> =>
    (await axios.get('/api/auth/aurora/choice')).data,
  choose: async (keep: string): Promise<{ state: string; kept: string; token?: string; relogin?: boolean }> =>
    (await axios.post('/api/auth/aurora/choice', { keep })).data,
  chooseLater: async (): Promise<void> => {
    await axios.post('/api/auth/aurora/choice/later');
  },
};

export const auroraLoginAdminApi = {
  info: async (): Promise<AuroraLoginInfo> => (await axios.get('/api/auth/admin/aurora/info')).data,
  accounts: async (): Promise<{
    accounts: AuroraLinkedAccount[];
    blocked_homes: string[];
    homes?: AuroraHomeWatch[];
    rescue_wait_days?: number;
    /** edge のノード ID が変わって見張りが止まっている（new_edge）ときだけ。self は今の edge（読めなければ無い）、prev は前の edge */
    watch_new_edge?: { self?: string; prev?: string };
  }> => (await axios.get('/api/auth/admin/aurora/accounts')).data,
  /** 見張りを今の edge のノード ID で始め直す（new_edge のときだけ。Docs/AuroraLoginMove.md 7.1） */
  restartWatch: async (body: {
    node_id: string;
    admin_password: string;
    admin_code: string;
  }): Promise<{ watching: boolean; watch_mode?: 'peer' | 'net'; watch_fail_reason?: string }> =>
    (await axios.post('/api/auth/admin/aurora/watch/restart', body)).data,
  rescue: async (
    id: string,
    body: { login_id: string; note: string; confirm_name: string; admin_password: string; admin_code: string },
  ): Promise<AuroraRescueResult> =>
    (await axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/rescue`, body)).data,
  undoRelink: async (id: string, body: { admin_password: string; admin_code: string }) =>
    axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/undo-relink`, body),
  rechoose: async (id: string, body: { admin_password: string; admin_code: string }) =>
    axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/rechoose`, body),
  suspend: async (id: string) => axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/suspend`),
  resume: async (id: string) => axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/resume`),
  remove: async (id: string) => axios.delete(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}`),
  blockHome: async (node: string, block: boolean) =>
    axios.post(`/api/auth/admin/aurora/homes/${encodeURIComponent(node)}/${block ? 'block' : 'unblock'}`),
  keys: async (): Promise<{ keys: AuroraPeerKey[] }> => (await axios.get('/api/auth/admin/aurora/keys')).data,
  acceptKey: async (node: string, kid: string) => axios.post(`/api/auth/admin/aurora/keys/${encodeURIComponent(node)}/accept`, { kid }),
  moves: async (): Promise<{ moves: AuroraAdminMove[]; delay_hours: number }> => (await axios.get('/api/auth/admin/aurora/moves')).data,
  cancelMove: async (id: string) => axios.post(`/api/auth/admin/aurora/moves/${encodeURIComponent(id)}/cancel`),
  homeLinks: async (): Promise<{ links: AuroraAdminHomeLink[]; delay_hours: number }> => (await axios.get('/api/auth/admin/aurora/home-links')).data,
  moveBlocks: async (): Promise<{ blocks: AuroraMoveBlock[] }> => (await axios.get('/api/auth/admin/aurora/move-blocks')).data,
  relinkMoveBlock: async (id: number, body: { note: string; confirm: string; admin_password: string; admin_code: string }) =>
    axios.post(`/api/auth/admin/aurora/move-blocks/${id}/relink`, body),
  cancelHomeLink: async (id: number) => axios.post(`/api/auth/admin/aurora/home-links/${id}/cancel`),
  cutHome: async (
    id: string,
    body: { node_id: string; user_id: string; also: { node_id: string; user_id: string }[]; note: string; confirm: string; admin_password: string; admin_code: string },
  ) => axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/homes/cut`, body),
  restoreHome: async (id: string, body: { node_id: string; user_id: string; note: string; admin_password: string; admin_code: string }) =>
    axios.post(`/api/auth/admin/aurora/accounts/${encodeURIComponent(id)}/homes/restore`, body),
  addedVia: async (node: string): Promise<{ homes: AuroraAddedViaHome[] }> =>
    (await axios.get(`/api/auth/admin/aurora/homes/${encodeURIComponent(node)}/added`)).data,
  audit: async (limit = 100): Promise<{ events: AuroraLoginEvent[] }> =>
    (await axios.get('/api/auth/admin/aurora/audit', { params: { limit } })).data,
  // 閉鎖の予告（6.4）と、入れなくなったときの連絡先
  closing: async (): Promise<SiteClosingAdmin> => (await axios.get('/api/auth/admin/aurora/closing')).data,
  setClosing: async (body: { date: string; message: string; confirm: string }): Promise<SiteClosingAdmin> =>
    (await axios.put('/api/auth/admin/aurora/closing', body)).data,
  withdrawClosing: async (): Promise<SiteClosingAdmin> => (await axios.delete('/api/auth/admin/aurora/closing')).data,
  setContact: async (contact: string): Promise<{ contact: string }> => (await axios.put('/api/auth/admin/site/contact', { contact })).data,
};

/** 閉鎖の予告と連絡先（ログインしていなくても読める）。読めなければ空。 */
export const loadSiteNotice = async (): Promise<SiteNotice> =>
  axios
    .get<SiteNotice>('/api/auth/site-notice')
    .then((r) => r.data)
    .catch(() => ({ contact: '' }));

/** 閉じる日（2027/2/1）。 */
export const closingDateText = (unix: number): string =>
  new Date(unix * 1000).toLocaleDateString('ja-JP', { timeZone: 'Asia/Tokyo', year: 'numeric', month: 'numeric', day: 'numeric' });

/** 記録の種類の日本語（管理画面）。 */
export const LOGIN_EVENT_LABELS: Record<string, string> = {
  request_started: 'ログインの要求を送った',
  request_failed: '要求を送れなかった',
  request_denied: '本人が拒否した',
  request_received: 'ログインの要求を受けた',
  request_limited: '要求が多すぎて断った',
  code_failed: 'コードの間違い',
  code_lockout_site: 'コードの間違いが多く入力を止めた',
  code_fail_alert: 'コードの間違いが鯖全体で多い（知らせだけ。入力は止めていない）',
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
  move_requested: '引っ越しを予約した',
  move_cancelled: '引っ越しを取り消した',
  move_done: '引っ越しが決まった',
  move_started: '引っ越しの要求を送った',
  move_scheduled: '引っ越しが予約された',
  move_received: '引っ越し証明を受け取った',
  move_failed: '引っ越し証明を受け取れなかった',
  move_rejected: '引っ越し証明を断った',
  relinked: '引っ越しでアカウントを付け替えた',
  choice_offered: '同じ人のアカウントが 2 つ。本人に選ばせた',
  account_chosen: '本人がアカウントを選んだ',
  superseded: '本人が選ばなかったので止めた',
  relink_undone: '管理者が付け替えを戻した',
  choice_reset: '管理者が選び直させた',
  site_closing_set: '閉じる予定を入れた',
  site_closing_withdrawn: '閉じる予定を取り下げた',
  site_contact_set: '入れなくなったときの連絡先を変えた',
  home_add_started: 'ホームを増やす要求を送った',
  home_add_requested: 'ホームを増やす予約をした',
  home_add_cancelled: 'ホームを増やす予約を取り消した',
  home_add_failed: 'ホームを増やせなかった（相手に届かない）',
  home_added: 'ホームが加わった（組ができた）',
  home_rejected: '相手のホームの証明を断った',
  home_linked: 'アカウントにホームを足した',
  move_blocked: '止めた鯖を含む引っ越しを断った',
  relinked_by_admin: '管理者が手で付け替えた',
  relink_by_admin_refused: '手の付け替えを、確かめ直しで断った',
  home_left: 'ホームが外れた（外した・相手が外した）',
  home_ended: 'ホームの組を終えた（相手に届かない）',
  home_cut: '管理者がホームを外した',
  home_restored: '管理者がホームを戻した',
  display_home_changed: '表示のホームを替えた',
  display_renamed: '表示名を替えた（表示のホームの替え）',
};

/** 日時（引っ越しの帯・画面）。 */
export const moveTimeText = (unix: number): string =>
  new Date(unix * 1000).toLocaleString('ja-JP', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });
