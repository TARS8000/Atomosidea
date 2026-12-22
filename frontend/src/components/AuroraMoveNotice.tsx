import { useEffect, useState } from 'react';
import { Link as RouterLink, useLocation, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { Alert, AlertTitle, Button, Container, Link } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { AuroraMoveNotices, auroraLoginApi, closingDateText, moveTimeText } from '../api/auroraLogin';

/**
 * 引っ越しの帯（Docs/AuroraLoginMove.md 4.5・4.8）。どの画面でも上に出る。
 *  - moving_out：この鯖からの引っ越しを予約中（鯖A。心当たりがなければ取り消す）
 *  - home_moving：ほかの鯖のアカウントで、ホーム鯖で引っ越しが予約されている（鯖B）
 *  - relinked：引っ越しで付け替えたことを 1 回だけ知らせる（鯖B。閉じたら出さない）
 *  - choice：同じ人のアカウントが 2 つ以上あり、選んでほしい（鯖B。4.9 の 4）。ログインのあと 1 回だけ選ぶ画面へ連れていく
 *  - home_closing：ほかの鯖のアカウントで、ホーム鯖が閉じる予定（鯖B。6.4 の 3）
 *  - adding_home：この鯖のアカウントに、ホームを足す予約がある（鯖A・鯖C。Docs/AuroraLoginMultiHome.md 3.7）
 *  - home_added：ホームが加わったことを 1 回だけ知らせる（鯖A・鯖C）
 *  - home_adding：ほかの鯖のアカウントで、ホームがほかの鯖を足す予約をしている（鯖B）
 *  - home_linked：ほかの鯖のアカウントに、ホームが足されたことを 1 回だけ知らせる（鯖B）
 */

// 読み込みは数秒に 1 回まで（画面を移るたびに API を呼ばない）
const TTL_MS = 10_000;
let cache: { at: number; user: string; v: AuroraMoveNotices | null } | null = null;

/** 取り消し・予約のあとに呼ぶ（次の画面ですぐ読み直す）。 */
export const invalidateMoveNotices = () => {
  cache = null;
};

const loadNotices = async (user: string): Promise<AuroraMoveNotices | null> => {
  if (cache && cache.user === user && Date.now() - cache.at < TTL_MS) return cache.v;
  const v = await axios
    .get<{ aurora_move?: AuroraMoveNotices }>('/api/auth/me')
    .then((r) => r.data.aurora_move ?? null)
    .catch(() => null);
  cache = { at: Date.now(), user, v };
  return v;
};

export const AuroraMoveBanner = () => {
  const { user } = useAuth();
  const { pathname } = useLocation();
  const navigate = useNavigate();
  const [n, setN] = useState<AuroraMoveNotices | null>(null);
  const userID = user?.userID ?? '';

  useEffect(() => {
    if (!userID) {
      setN(null);
      return;
    }
    let alive = true;
    loadNotices(userID).then((v) => alive && setN(v));
    return () => {
      alive = false;
    };
  }, [userID, pathname]);

  // 選んでほしいときは、このタブで 1 回だけ選ぶ画面へ（ログインの直後）。あとは帯から
  const needChoice = !!n?.choice;
  useEffect(() => {
    if (!needChoice || !userID || pathname === '/aurora/choose') return;
    const key = `aurora_choice_prompted:${userID}`;
    if (sessionStorage.getItem(key)) return;
    sessionStorage.setItem(key, '1');
    navigate('/aurora/choose');
  }, [needChoice, userID, pathname, navigate]);

  if (!n) return null;
  const dismissRelinked = () => {
    setN({ ...n, relinked: undefined });
    invalidateMoveNotices();
    auroraLoginApi.relinkedSeen().catch(() => undefined);
  };
  const dismissHomeAdded = () => {
    setN({ ...n, home_added: undefined });
    invalidateMoveNotices();
    auroraLoginApi.homeLinkSeen().catch(() => undefined);
  };
  const dismissHomeLinked = () => {
    setN({ ...n, home_linked: undefined });
    invalidateMoveNotices();
    auroraLoginApi.myHomesSeen().catch(() => undefined);
  };
  const onSettings = pathname === '/settings/security';
  return (
    <>
      {n.adding_home && (
        <Container sx={{ mb: 2 }}>
          <Alert severity="warning">
            <AlertTitle sx={{ mb: 0.5 }}>ホームを増やす予約があります</AlertTitle>
            「{n.adding_home.peer_name || 'ほかの鯖'}」をホームに足す予約があります（{moveTimeText(n.adding_home.effective_at)} に決まります）。
            {!n.adding_home.acked && '（相手の鯖がまだ予約を受け取っていません。受け取らないまま決まる時刻になると、取り消されます。）'}
            心当たりがなければ取り消して、パスワードを変えてください。
            {!onSettings && (
              <>
                {' '}
                <Link component={RouterLink} to="/settings/security">
                  取り消す
                </Link>
              </>
            )}
          </Alert>
        </Container>
      )}
      {n.home_added && (
        <Container sx={{ mb: 2 }}>
          <Alert
            severity="success"
            action={
              <Button color="inherit" size="small" onClick={dismissHomeAdded}>
                閉じる
              </Button>
            }
          >
            「{n.home_added.peer_name || 'ほかの鯖'}」がホームに加わりました。ほかの鯖のこのアカウントに、どちらの鯖からでも入れます。
          </Alert>
        </Container>
      )}
      {n.moving_out && (
        <Container sx={{ mb: 2 }}>
          <Alert severity="error">
            <AlertTitle sx={{ mb: 0.5 }}>引っ越しを予約しました</AlertTitle>
            「{n.moving_out.to_name || 'ほかの鯖'}」への引っ越しが {moveTimeText(n.moving_out.effective_at)} に決まります。
            {n.moving_out.acked === false && '（引っ越し先がまだ予約を受け取っていません。受け取らないまま決まる時刻になると、取り消されます。）'}
            心当たりがなければ取り消して、パスワードを変えてください。
            {!onSettings && (
              <>
                {' '}
                <Link component={RouterLink} to="/settings/security">
                  取り消す
                </Link>
              </>
            )}
          </Alert>
        </Container>
      )}
      {n.home_moving && (
        <Container sx={{ mb: 2 }}>
          <Alert severity="warning">
            ホーム鯖で、「{n.home_moving.to_name || 'ほかの鯖'}」への引っ越しが予約されています（{moveTimeText(n.home_moving.at)} に決まります）。
            心当たりがなければ、ホーム鯖で取り消してください。
          </Alert>
        </Container>
      )}
      {n.home_adding && (
        <Container sx={{ mb: 2 }}>
          <Alert severity="warning">
            ホーム（{n.home_adding.home_name || 'ほかの鯖'}）で、「{n.home_adding.to_name || 'ほかの鯖'}」をホームに足す予約があります（
            {moveTimeText(n.home_adding.at)} に決まります）。心当たりがなければ、「{n.home_adding.home_name || 'ホームの鯖'}」か「
            {n.home_adding.to_name || '足す鯖'}」で取り消してください。
          </Alert>
        </Container>
      )}
      {n.home_linked && (
        <Container sx={{ mb: 2 }}>
          <Alert
            severity="info"
            action={
              <Button color="inherit" size="small" onClick={dismissHomeLinked}>
                閉じる
              </Button>
            }
          >
            このアカウントは、「{n.home_linked.name || 'ほかの鯖'}」からも入れるようになりました。
          </Alert>
        </Container>
      )}
      {n.home_closing && (
        <Container sx={{ mb: 2 }}>
          <Alert severity="warning">
            {`ホーム鯖（${n.home_closing.home_name || 'ほかの鯖'}）は ${closingDateText(n.home_closing.at)} ` +
              (n.home_closing.at * 1000 <= Date.now()
                ? 'に閉じる予定でした（まだ動いています）。閉じる前に引っ越してください。閉じたあとは、このアカウントに入れなくなります。'
                : 'に閉じます。それまでに引っ越さないと、閉じたあと、このアカウントに入れなくなります。') +
              'ほかの鯖にもアカウントがあるなら、その鯖の「ほかの鯖から引っ越してくる」から引っ越してください。'}
          </Alert>
        </Container>
      )}
      {n.choice && pathname !== '/aurora/choose' && (
        <Container sx={{ mb: 2 }}>
          <Alert
            severity="warning"
            action={
              <Button color="inherit" size="small" component={RouterLink} to="/aurora/choose">
                選ぶ
              </Button>
            }
          >
            この鯖に、あなたのアカウントがほかにもあります（ホーム鯖を引っ越す前のもの）。どれを使うか選んでください。
          </Alert>
        </Container>
      )}
      {n.relinked && (
        <Container sx={{ mb: 2 }}>
          <Alert
            severity="info"
            action={
              <Button color="inherit" size="small" onClick={dismissRelinked}>
                閉じる
              </Button>
            }
          >
            ホーム鯖が「{n.relinked.from_name || '前の鯖'}」から「{n.relinked.to_name || '新しい鯖'}」に替わりました（引っ越し）。
            作品・チームはそのままです。
          </Alert>
        </Container>
      )}
    </>
  );
};
