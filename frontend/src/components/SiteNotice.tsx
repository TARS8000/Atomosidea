import { useEffect, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import { Alert, AlertTitle, Box, Container, Link, Typography } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { SiteNotice, closingDateText, loadSiteNotice } from '../api/auroraLogin';

/**
 * 閉鎖の予告と、入れなくなったときの連絡先（Docs/AuroraLoginMove.md 6.4・7.2 の 1）。
 * どちらもログインしていない人にも出すので、/api/auth/site-notice（ログイン不要）から読む。
 */

// 読み込みは 1 分に 1 回まで（画面を移るたびに API を呼ばない）
const TTL_MS = 60_000;
let cache: { at: number; v: SiteNotice } | null = null;
let inflight: Promise<SiteNotice> | null = null;

/** 管理画面で予告・連絡先を変えたあとに呼ぶ（次の画面ですぐ読み直す）。 */
export const invalidateSiteNotice = () => {
  cache = null;
};

const load = (): Promise<SiteNotice> => {
  if (cache && Date.now() - cache.at < TTL_MS) return Promise.resolve(cache.v);
  if (!inflight) {
    inflight = loadSiteNotice().then((v) => {
      cache = { at: Date.now(), v };
      inflight = null;
      return v;
    });
  }
  return inflight;
};

export const useSiteNotice = (): SiteNotice | null => {
  const [v, setV] = useState<SiteNotice | null>(cache?.v ?? null);
  useEffect(() => {
    let alive = true;
    load().then((n) => alive && setV(n));
    return () => {
      alive = false;
    };
  }, []);
  return v;
};

/**
 * この鯖が閉じる予定の帯（6.4 の 2）。管理者でない全員に、どの画面でも出す（管理者は管理画面で見る）。
 * bare：紹介ページなど、本文の Container の外に描くとき（ヘッダーの下の余白を取る）。
 */
export const SiteClosingBanner = ({ bare = false }: { bare?: boolean }) => {
  const { user, isAuthenticated } = useAuth();
  const n = useSiteNotice();
  if (!n?.closing || user?.isAdmin) return null;
  // 閉じる日を過ぎてもまだ動いている（見直し L-6）
  const past = n.closing.at * 1000 <= Date.now();
  // ほかの鯖のアカウントで入っている人には、引っ越しの話は当てはまらない（見直し L-3）
  const guest = user?.provider === 'aurora';
  const alert = (
    <Alert severity="warning">
      <AlertTitle sx={{ mb: 0.5 }}>
        {past
          ? `この鯖は ${closingDateText(n.closing.at)} に閉じる予定でした（まだ動いています）`
          : `この鯖は ${closingDateText(n.closing.at)} に閉じます`}
      </AlertTitle>
      {n.closing.message && (
        <Typography variant="body2" sx={{ mb: 0.5, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
          {n.closing.message}
        </Typography>
      )}
      {guest ? (
        <Typography variant="body2">
          {'この鯖にある作品は、閉じると見られなくなります。あなたのアカウントは、あなたのホーム鯖のものなので、そのまま使えます。'}
        </Typography>
      ) : (
        <Typography variant="body2">
          {'ほかの鯖も使っているなら、引っ越し先の鯖で「ほかの鯖から引っ越してくる」から引っ越してください。閉じたあとは、この鯖のアカウントでほかの鯖に入れなくなります。'}
          {isAuthenticated ? (
            <Link component={RouterLink} to="/settings/security">
              引っ越しの説明と、あなたが許可している鯖
            </Link>
          ) : (
            <Link component={RouterLink} to="/login">
              ログインして、許可している鯖を確かめる
            </Link>
          )}
        </Typography>
      )}
    </Alert>
  );
  if (bare) {
    return (
      <Container sx={{ pt: { xs: 2, sm: 3 } }}>
        <Box>{alert}</Box>
      </Container>
    );
  }
  return <Container sx={{ mb: 2 }}>{alert}</Container>;
};

/** ログインの画面の「入れなくなったとき：…」（7.2 の 1。空なら出さない）。 */
export const SiteContactNote = () => {
  const n = useSiteNotice();
  if (!n?.contact) return null;
  return (
    <Typography variant="body2" color="text.secondary" sx={{ mt: 2, alignSelf: 'stretch', whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
      入れなくなったとき：{n.contact}
    </Typography>
  );
};
