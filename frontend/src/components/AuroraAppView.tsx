import { useEffect, useState } from 'react';
import { Link as RouterLink, useParams } from 'react-router-dom';
import axios from 'axios';
import { Alert, Button, Chip, CircularProgress, Container, Stack, Typography } from '@mui/material';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import HubIcon from '@mui/icons-material/Hub';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import {
  AuroraApp,
  AuroraAppKind,
  NOT_IN_USE_TEXT,
  appKindPath,
  auroraApi,
  auroraAppErrorText,
  formatDate,
  formatNodeId,
  isAppId,
  isCoreMissing,
  isNodeId,
  isSafeAppUrl,
} from '../api/aurora';
import AuroraAppFrame from './AuroraAppFrame';
import { APP_KIND_LABEL, AppKindIcon } from './AuroraAppCard';

const APPS_OFF_TEXT = 'この鯖ではほかの鯖のゲーム・静的サイトは見られません。';

/**
 * ほかの鯖のゲーム・静的サイトのページ（/aurora/:node/games/:id・/aurora/:node/sites/:id。Docs/AuroraLink.md 4.13.10）。
 * 中身は相手の鯖の人が作った HTML・JavaScript なので、この鯖の画面とは別のサイト（AURORA_APPS_ORIGIN）の sandbox の iframe で動かし、
 * 枠の上にいつも注意を出す。題・説明は相手の鯖が書いたものなので、文字としてだけ表示する（リンクにしない）。
 */
const AuroraAppView = ({ kind }: { kind: AuroraAppKind }) => {
  const { node = '', id = '' } = useParams<{ node: string; id: string }>();
  // URL の ID の形が違えば API を呼ばずに「見つかりません」
  const valid = isNodeId(node) && isAppId(id);
  const label = APP_KIND_LABEL[kind];

  const [app, setApp] = useState<AuroraApp | null>(null);
  const [loading, setLoading] = useState(valid);
  const [error, setError] = useState('');

  useEffect(() => {
    if (!valid) return;
    const ctrl = new AbortController();
    setLoading(true);
    setError('');
    setApp(null);
    (async () => {
      try {
        // ほかの鯖のアプリを見られる鯖か（AURORA_APPS_ORIGIN・全体の設定）を先に確かめる
        const st = await auroraApi.status();
        if (ctrl.signal.aborted) return;
        if (!st.installed) {
          setError(NOT_IN_USE_TEXT);
          return;
        }
        if (!st.apps.enabled) {
          setError(APPS_OFF_TEXT);
          return;
        }
        const a = await auroraApi.app(kind, node, id, ctrl.signal);
        if (!ctrl.signal.aborted) setApp(a);
      } catch (err) {
        if (axios.isCancel(err) || ctrl.signal.aborted) return;
        setError(isCoreMissing(err) ? NOT_IN_USE_TEXT : auroraAppErrorText(err, kind));
      } finally {
        if (!ctrl.signal.aborted) setLoading(false);
      }
    })();
    return () => ctrl.abort();
  }, [kind, node, id, valid]);

  const backTo = `/aurora?kind=${appKindPath(kind)}${isNodeId(node) ? `&node=${node}` : ''}`;
  const backButton = (
    <Button component={RouterLink} to={backTo} startIcon={<ArrowBackIcon />} sx={{ mb: 2 }}>
      Aurora の一覧へ
    </Button>
  );

  if (!valid) {
    return (
      <Container>
        {backButton}
        <Alert severity="warning">見つかりません。</Alert>
      </Container>
    );
  }
  if (loading) {
    return (
      <Container sx={{ display: 'flex', justifyContent: 'center', mt: 4 }}>
        <CircularProgress />
      </Container>
    );
  }
  if (error || !app) {
    return (
      <Container>
        {backButton}
        <Alert severity="error">{error || '見つかりません。'}</Alert>
      </Container>
    );
  }

  const serverName = app.node_name || formatNodeId(app.node_id);
  // core が作った URL を、ここでももう一度確かめる（通らなければ枠もリンクも出さない）
  const safe = isSafeAppUrl(app.url, app.kind, app.node_id, app.id);
  const appHost = safe ? new URL(app.url).host : '';
  const thisOne = kind === 'game' ? 'このゲームは' : 'この静的サイトは';

  return (
    <Container maxWidth={kind === 'game' ? 'lg' : 'xl'}>
      {backButton}
      <Typography variant="h4" component="h1" gutterBottom sx={{ wordBreak: 'break-word' }}>
        {app.title}
      </Typography>
      <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap" alignItems="center" sx={{ mb: 2 }}>
        <Chip icon={<AppKindIcon kind={kind} />} label={`${serverName} の${label}`} title={formatNodeId(app.node_id)} />
        <Chip icon={<HubIcon />} label="ほかの鯖" color="secondary" variant="outlined" />
        {formatDate(app.created_at) && (
          <Typography variant="subtitle1" color="text.secondary">
            投稿日: {formatDate(app.created_at)}
          </Typography>
        )}
      </Stack>

      {!safe ? (
        <Alert severity="error" sx={{ mb: 2 }}>
          この{label}を開く URL が正しくないので、開けません（この鯖の Aurora-Link の設定を管理者に確かめてもらってください）。
        </Alert>
      ) : (
        <>
          <Alert severity="warning" sx={{ mb: 2, wordBreak: 'break-word' }}>
            {thisOne}、Aurora-Link でつながっているほかの鯖（{serverName}）の利用者が作ったものです。安全のため、この鯖とは別のサイト（
            {appHost}）で動かしています。中でこの鯖のパスワードや個人情報を入力しないでください。
          </Alert>
          <AuroraAppFrame app={app} />
          <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} alignItems={{ sm: 'center' }} sx={{ mb: 2 }}>
            <Button
              component="a"
              href={app.url}
              target="_blank"
              rel="noopener noreferrer"
              referrerPolicy="no-referrer"
              variant="outlined"
              startIcon={<OpenInNewIcon />}
              sx={{ alignSelf: 'flex-start' }}
            >
              新しいタブで開く
            </Button>
            <Typography variant="caption" color="text.secondary">
              新しいタブでは、枠の中の制限（ポップアップ・ダイアログなど）がかからないかわりに、この注意書きも出ません。
            </Typography>
          </Stack>
        </>
      )}

      <Typography variant="body1" sx={{ mt: 2, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
        {app.description}
      </Typography>
      <Typography variant="caption" color="text.secondary" component="p" sx={{ mt: 3 }}>
        {thisOne} Aurora-Link でつながっている別の鯖（{serverName}）のものです。内容はその鯖が管理しています。
      </Typography>
    </Container>
  );
};

export default AuroraAppView;
