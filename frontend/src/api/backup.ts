import axios from 'axios';

/**
 * 鍵とデータのバックアップの記録（管理者だけ。Docs/AuroraLoginMove.md 3.6）。
 * 記録は backup.sh・restore.sh --check が書き、auth-service は読むだけ。
 */

export interface BackupNotice {
  /** none：1 つも無い／key_changed：今の鍵のバックアップが無い／old：古い／no_check：戻せるか確かめていない */
  code: 'none' | 'key_changed' | 'old' | 'no_check';
  level: 'warn' | 'alert';
  days?: number;
}

export interface BackupState {
  /** この鯖がホーム鯖になれる（ほかの鯖へのログインを許可できる） */
  home: boolean;
  node_id?: string;
  kid?: string;
  last_at: number | null;
  last_scope?: string;
  last_bytes?: number;
  last_file?: string;
  last_node_id_ok: boolean | null;
  last_kid_ok: boolean | null;
  /** 今の鍵（ノード ID とログインの鍵）の入ったバックアップがある。null は分からない（Aurora-Link に届かない） */
  current_ok: boolean | null;
  last_check_at: number | null;
  warn: '' | 'warn' | 'alert';
  notices: BackupNotice[];
  warn_days: number;
  alert_days: number;
  check_days: number;
  /** いま、ほかの鯖へのログインの許可が止まっている（3.7） */
  blocks_approve: boolean;
}

export const backupApi = {
  state: async (): Promise<BackupState> => (await axios.get('/api/auth/admin/backup')).data,
};

/** 知らせ 1 つの文。 */
export const backupNoticeText = (n: BackupNotice): string => {
  switch (n.code) {
    case 'none':
      return '鍵とアカウントのバックアップがまだありません。この鯖が壊れると、ほかの鯖にいるこの鯖の利用者は、全員アカウントに入れなくなります。';
    case 'key_changed':
      return 'バックアップのあとに鯖の鍵が変わりました。今の鍵のバックアップがありません。';
    case 'old':
      return `最後のバックアップは ${n.days ?? 0} 日前です。`;
    case 'no_check':
      return 'バックアップから戻せるか、しばらく確かめていません（restore.sh --check）。';
  }
};

export const BACKUP_HOWTO =
  'サーバーでリポジトリの一番上の ./backup.sh（Windows は backup.bat）を動かします。置き場所・合言葉・毎日動かす方法は README の「バックアップ」にあります。';

export const BACKUP_BLOCKS_TEXT = 'バックアップを取るまで、この鯖の人はほかの鯖へのログインを許可できません。';
