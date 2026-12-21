import { useEffect, useState } from 'react';
import { Link as RouterLink, useLocation } from 'react-router-dom';
import { Alert, AlertTitle, Container, Link, Stack, Typography } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { BACKUP_BLOCKS_TEXT, BACKUP_HOWTO, BackupState, backupApi, backupNoticeText } from '../api/backup';

/**
 * バックアップの知らせ（Docs/AuroraLoginMove.md 3.6）。
 *  - BackupAlerts：知らせの一覧（管理画面の「ほかの鯖のアカウント」の上）
 *  - BackupBanner：管理者が開くどの画面でも上に出る帯（ホーム鯖になれる鯖で、知らせがあるときだけ）
 *  - BackupStatusLine：「ログイン共有」を ON にする確かめの文に足す 1 行
 */

const fmtDate = (sec: number | null) => (sec ? new Date(sec * 1000).toLocaleString('ja-JP') : 'まだありません');

export const BackupAlerts = ({ state }: { state: BackupState }) => (
  <Stack spacing={1}>
    {state.notices.map((n) => (
      <Alert key={n.code} severity={n.level === 'alert' ? 'error' : 'warning'}>
        {backupNoticeText(n)}
        {(n.code === 'none' || n.code === 'key_changed') && state.blocks_approve && <>{BACKUP_BLOCKS_TEXT}</>}
      </Alert>
    ))}
    {state.notices.length > 0 && (
      <Typography variant="body2" color="text.secondary">
        {BACKUP_HOWTO}
      </Typography>
    )}
  </Stack>
);

/** 最後のバックアップ・最後に確かめた日（管理画面の InfoRow の中身）。 */
export const backupSummary = (state: BackupState) => ({
  last: state.last_at
    ? `${fmtDate(state.last_at)}（${state.last_scope === 'all' ? '作品も' : '鍵・.env・アカウント'}）`
    : 'まだありません',
  check: fmtDate(state.last_check_at),
});

// 帯の読み込みは数秒に 1 回まで（画面を次々に移っても、そのたびに API を呼ばない）。
// 管理画面（/admin/aurora）は自分で読み直すので、ここが少し古くても、バックアップを取ったら長くても数秒で消える
const BANNER_TTL_MS = 10_000;
let bannerCache: { at: number; state: BackupState | null } | null = null;
let bannerLoading: Promise<BackupState | null> | null = null;

const loadBannerState = (): Promise<BackupState | null> => {
  if (bannerCache && Date.now() - bannerCache.at < BANNER_TTL_MS) return Promise.resolve(bannerCache.state);
  if (!bannerLoading) {
    bannerLoading = backupApi
      .state()
      .catch(() => null)
      .then((s) => {
        bannerCache = { at: Date.now(), state: s };
        bannerLoading = null;
        return s;
      });
  }
  return bannerLoading;
};

export const BackupBanner = () => {
  const { user } = useAuth();
  const { pathname } = useLocation();
  const [state, setState] = useState<BackupState | null>(null);
  const isAdmin = !!user?.isAdmin;

  useEffect(() => {
    if (!isAdmin) {
      setState(null);
      return;
    }
    let alive = true;
    loadBannerState().then((s) => {
      if (alive) setState(s);
    });
    return () => {
      alive = false;
    };
    // 画面を移ったら読み直す（ただし数秒に 1 回まで。バックアップを取ったら、そのあとの画面で消える）
  }, [isAdmin, pathname]);

  if (!state || !state.home || state.warn === '') return null;
  const top = state.notices.find((n) => n.level === 'alert') ?? state.notices[0];
  if (!top) return null;
  return (
    // 各ページと同じ Container で包み、左右の端を本文にそろえる
    <Container sx={{ mb: 2 }}>
      <Alert severity={state.warn === 'alert' ? 'error' : 'warning'}>
        <AlertTitle sx={{ mb: 0.5 }}>バックアップ（管理者だけに出ています）</AlertTitle>
        {backupNoticeText(top)}
        {(top.code === 'none' || top.code === 'key_changed') && state.blocks_approve && <>{BACKUP_BLOCKS_TEXT}</>}
        <Link component={RouterLink} to="/admin/aurora">
          くわしく
        </Link>
      </Alert>
    </Container>
  );
};

export const BackupStatusLine = () => {
  const [state, setState] = useState<BackupState | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let alive = true;
    backupApi
      .state()
      .then((s) => alive && setState(s))
      .catch(() => alive && setFailed(true));
    return () => {
      alive = false;
    };
  }, []);
  if (failed) return <Typography variant="body2" color="text.secondary">バックアップの状態を読み込めませんでした。</Typography>;
  if (!state) return null;
  if (state.blocks_approve || state.last_at === null) {
    return (
      <Typography variant="body2" color="error">
        バックアップ：今の鍵のバックアップがありません。取るまで、この鯖の人は相手の鯖へのログインを許可できません（相手の鯖の人がこの鯖に入るのは使えます）。
      </Typography>
    );
  }
  return (
    <Typography variant="body2" color={state.warn ? 'warning.main' : 'text.secondary'}>
      バックアップ：最後は {fmtDate(state.last_at)}。この鯖の鍵を無くすと、相手の鯖にいるこの鯖の利用者は入れなくなるので、毎日取ってください。
    </Typography>
  );
};
