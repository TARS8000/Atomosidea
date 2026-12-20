import React, { useEffect, useState } from 'react';
import { useParams, useLocation, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { Box, Typography, Container, Paper, Alert, Button, Stack } from '@mui/material';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import EditIcon from '@mui/icons-material/Edit';
import { useAuth } from '../context/AuthContext';
import { ContentProgress } from '../api/progress';
import ProcessingProgress from '../components/ProcessingProgress';
import ShareLinkPanel from '../components/ShareLinkPanel';
import { detailApiUrl, shareTokenFromSearch } from '../api/shareLink';

/** GET /api/static-sites/:id が返す静的サイト情報。 */
interface StaticSite {
  id: string;
  user_id?: string;
  uploader_id?: string; // バックエンドから uploader_id で返ってくる場合にも対応
  title: string;
  description: string;
  minio_path: string;
  /** 公開 URL の末尾に付けるエントリーポイント（例: index.html）のパス。 */
  entry_point_path: string;
  thumbnail_url: string;
  status: string;
  processing_details: string;
  created_at: string;
  /** 後処理（スキャン・展開・配置）の進み具合。処理中だけ入る。 */
  progress?: ContentProgress;
  /** リンク限定（共有リンクを知っている人だけが見られる）か */
  is_private?: boolean;
  /** 共有リンクのトークン（投稿者本人にだけ返る） */
  share_token?: string;
}

// これらの status になったらポーリングを止める（スキャン・展開の終端状態）
const TERMINAL_STATUSES = ['public', 'error', 'failed', 'invalid', 'quarantined'];

/**
 * 静的サイトの詳細ページ。処理完了までは状態をポーリングし、公開後はサイトへのリンクと
 * クリックで別タブを開くプレビュー（iframe）を表示する。投稿者には編集ボタンを表示する。
 */
const StaticSiteDetailPage: React.FC = () => {
  const { id } = useParams<{ id: string }>();
  const location = useLocation();
  const navigate = useNavigate();
  const { user } = useAuth();

  // アップロード直後の遷移では location.state で初期 status が渡される（無ければ 'unknown'）
  const initialStatus = (location.state as { initialStatus?: string })?.initialStatus || 'unknown';
  // 共有リンク（?share=）で開かれたときのトークン。詳細 API にそのまま渡す
  const shareToken = shareTokenFromSearch(location.search);

  const [staticSite, setStaticSite] = useState<StaticSite | null>(null);
  const [loading, setLoading] = useState<boolean>(true);
  const [error, setError] = useState<string | null>(null);
  const [currentStatus, setCurrentStatus] = useState<string>(initialStatus);

  // 公開サイトを配信するドメイン（サイト ID をサブドメインにして配信する）
  const staticSiteDomain = process.env.NEXT_PUBLIC_STATIC_SITE_DOMAIN || 'localhost';

  // サイト情報を取得し、終端状態になるまで 3 秒ごとにポーリングする。
  // currentStatus が変わるたびに effect が再実行され、取得とポーリング設定をやり直す。
  useEffect(() => {
    let pollingInterval: number;

    // サイト情報を 1 回取得し、終端状態ならポーリングを止める。
    const fetchStaticSite = async () => {
      try {
        const response = await axios.get<StaticSite>(detailApiUrl('static-sites', id ?? '', shareToken));
        setStaticSite(response.data);
        setCurrentStatus(response.data.status);

        if (TERMINAL_STATUSES.includes(response.data.status)) {
          setLoading(false);
          clearInterval(pollingInterval);
        }
      } catch (err) {
        console.error('Failed to fetch static site:', err);
        // 非公開・チーム限定で閲覧権限が無い場合も 404 が返る
        if (axios.isAxiosError(err) && err.response?.status === 404) {
          setError('静的サイトが見つからないか、閲覧する権限がありません。');
        } else {
          setError('静的サイトの読み込みに失敗しました。');
        }
        setLoading(false);
        clearInterval(pollingInterval);
      }
    };

    if (id) {
      fetchStaticSite();
      if (!TERMINAL_STATUSES.includes(currentStatus)) {
        pollingInterval = window.setInterval(fetchStaticSite, 3000);
      }

      return () => {
        clearInterval(pollingInterval);
      };
    } else {
      setError('サイトIDが指定されていません。');
      setLoading(false);
    }
  }, [id, currentStatus, shareToken]);

  /** 編集ページへ遷移する。 */
  const handleEditClick = () => {
    navigate(`/edit-static-site/${id}`);
  };

  // 読み込み中・スキャン中・処理中は進み具合（progress があれば段階と %、無ければ status に応じた文言）を表示する
  if (loading || (staticSite && (staticSite.status === 'scanning' || staticSite.status === 'processing'))) {
    let message = 'サイトを準備中...';
    if (staticSite?.status === 'scanning') {
      message = 'セキュリティスキャンを実行中...';
    } else if (staticSite?.status === 'processing') {
      message = staticSite?.processing_details || 'サイトファイルを準備中...';
    }
    return (
        <Container maxWidth="md" sx={{ mb: 4 }}>
          <ProcessingProgress progress={staticSite?.progress} fallback={message} />
        </Container>
    );
  }

  if (error) {
    return (
        <Container maxWidth="md" sx={{ mt: 4, mb: 4 }}>
          <Alert severity="error">{error}</Alert>
        </Container>
    );
  }

  if (!staticSite) {
    return (
        <Container maxWidth="md" sx={{ mt: 4, mb: 4 }}>
          <Alert severity="info">静的サイトが見つかりませんでした。</Alert>
        </Container>
    );
  }

  // 公開済みの場合のみ、サイト ID をサブドメインにした配信 URL（ポート 3001）を組み立てる
  const publicSiteUrl = staticSite.status === 'public'
      ? `http://${staticSite.id}.${staticSiteDomain}:3001/${staticSite.entry_point_path}`
      : '';

  // ★ 修正: 柔軟なID判定ロジック (表記揺れ・大文字小文字の差異をカバー)
  const currentUserId = user
      ? ((user as any).user_id || (user as any).id || (user as any).userId || (user as any).userID || (user as any).sub)
      : null;

  const siteOwnerId = staticSite
      ? (staticSite.user_id || staticSite.uploader_id || (staticSite as any).uploaderId)
      : null;

  // ログインユーザーとサイト所有者の ID を、前後空白と大文字小文字を無視して比較する
  const isOwner = Boolean(
      currentUserId &&
      siteOwnerId &&
      String(currentUserId).toLowerCase().trim() === String(siteOwnerId).toLowerCase().trim()
  );

  return (
      <Container maxWidth="lg" sx={{ mt: { xs: 2, sm: 4 }, mb: 4 }}>
        {/* サイト情報（タイトル・説明・日時）と、状態に応じた操作ボタン・メッセージ */}
        <Paper elevation={3} sx={{ p: { xs: 2, sm: 4 }, mb: { xs: 2, sm: 4 } }}>
          <Typography variant="h4" component="h1" gutterBottom sx={{ wordBreak: 'break-word' }}>
            {staticSite.title}
          </Typography>
          <Typography variant="body1" color="text.secondary" paragraph sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
            {staticSite.description || '説明はありません。'}
          </Typography>
          <Typography variant="caption" color="text.disabled">
            アップロード日時: {new Date(staticSite.created_at).toLocaleString()}
          </Typography>

          {/* 公開済み: 別タブで開くボタンと、所有者向けの編集ボタン */}
          {staticSite.status === 'public' && publicSiteUrl && (
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={{ xs: 1, sm: 2 }} sx={{ mt: 3 }}>
                <Button
                    variant="contained"
                    color="primary"
                    startIcon={<OpenInNewIcon />}
                    href={publicSiteUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                >
                  新しいタブで開く
                </Button>
                {isOwner && (
                    <Button
                        variant="outlined"
                        color="secondary"
                        startIcon={<EditIcon />}
                        onClick={handleEditClick}
                    >
                      編集
                    </Button>
                )}
              </Stack>
          )}

          {/* 処理失敗系の状態 */}
          {(staticSite.status === 'error' || staticSite.status === 'failed' || staticSite.status === 'invalid') && (
              <Alert severity="error" sx={{ mt: 3 }}>
                サイトの処理中にエラーが発生しました{staticSite.processing_details ? `: ${staticSite.processing_details}` : '。'}
              </Alert>
          )}

          {/* スキャンで隔離された状態 */}
          {staticSite.status === 'quarantined' && (
              <Alert severity="warning" sx={{ mt: 3 }}>
                セキュリティスキャンで問題が検出されたため、このサイトは公開されていません。
              </Alert>
          )}
        </Paper>

        {/* 公開済みサイトのプレビュー。クリックすると別タブでサイトを開く */}
        {staticSite.status === 'public' && publicSiteUrl && (
            <Paper elevation={3} sx={{ p: { xs: 1, sm: 2 }, height: { xs: '70vh', sm: '80vh' }, overflow: 'hidden', display: 'flex', flexDirection: 'column' }}>
              <Typography variant="h6" gutterBottom>
                プレビュー (クリックでサイトを開く)
              </Typography>

              <Box
                  onClick={() => window.open(publicSiteUrl, '_blank', 'noopener,noreferrer')}
                  sx={{
                    position: 'relative',
                    width: '100%',
                    flex: 1,
                    minHeight: 0,
                    cursor: 'pointer',
                    borderRadius: 1,
                    overflow: 'hidden',
                    '&:hover .iframe-overlay': {
                      backgroundColor: 'rgba(0, 0, 0, 0.08)',
                    },
                    '&:hover .launch-badge': {
                      opacity: 1,
                    },
                    // タッチ端末はホバーできないため、バッジを常に表示する
                    '@media (hover: none)': {
                      '& .launch-badge': { opacity: 1 },
                    },
                  }}
              >
                {/* pointerEvents: 'none' で iframe 内の操作を無効にし、クリックを外側の Box に渡す */}
                <iframe
                    src={publicSiteUrl}
                    title={staticSite.title}
                    style={{
                      width: '100%',
                      height: '100%',
                      border: 'none',
                      pointerEvents: 'none',
                    }}
                    sandbox="allow-scripts allow-forms allow-popups allow-modals allow-pointer-lock allow-same-origin"
                />

                {/* ホバー時にプレビューを少し暗くするオーバーレイ */}
                <Box
                    className="iframe-overlay"
                    sx={{
                      position: 'absolute',
                      top: 0,
                      left: 0,
                      width: '100%',
                      height: '100%',
                      transition: 'background-color 0.2s ease',
                    }}
                />

                {/* ホバー時に中央へ表示する「別タブで表示」バッジ */}
                <Box
                    className="launch-badge"
                    sx={{
                      position: 'absolute',
                      top: '50%',
                      left: '50%',
                      transform: 'translate(-50%, -50%)',
                      whiteSpace: 'nowrap',
                      opacity: 0,

                      transition: 'opacity 0.2s ease',
                      backgroundColor: 'rgba(0, 0, 0, 0.75)',
                      color: '#fff',
                      px: 3,
                      py: 1.5,
                      borderRadius: 2,
                      display: 'flex',
                      alignItems: 'center',
                      gap: 1,
                      boxShadow: 3,
                      pointerEvents: 'none',
                    }}
                >
                  <OpenInNewIcon fontSize="small" />
                  <Typography variant="subtitle2" fontWeight="bold">
                    クリックして別タブで表示
                  </Typography>
                </Box>
              </Box>
            </Paper>
        )}

        {isOwner && (
            <ShareLinkPanel
                key={staticSite.id}
                kind="static-sites"
                id={staticSite.id}
                initial={{ is_private: Boolean(staticSite.is_private), share_token: staticSite.share_token }}
            />
        )}
      </Container>
  );
};

export default StaticSiteDetailPage;