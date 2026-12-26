import { useState, useEffect } from 'react';
import { useParams, useNavigate, Link as RouterLink, useLocation } from 'react-router-dom';
import axios from 'axios';
import { Container, Typography, Box, Alert, Paper, Button, IconButton, Tooltip } from '@mui/material';
import FullscreenIcon from '@mui/icons-material/Fullscreen';
import FullscreenExitIcon from '@mui/icons-material/FullscreenExit';
import EditIcon from '@mui/icons-material/Edit';
import SettingsIcon from '@mui/icons-material/Settings';
import { useAuth } from '../context/AuthContext';
import { ContentProgress } from '../api/progress';
import ProcessingProgress from '../components/ProcessingProgress';
import ShareLinkPanel from '../components/ShareLinkPanel';
import { detailApiUrl, shareTokenFromSearch } from '../api/shareLink';
import { useElementWidth } from '../hooks/useElementWidth';
import { useFrameFullscreen, PSEUDO_FULLSCREEN_SX } from '../hooks/useFrameFullscreen';
import AdminBadge from '../components/AdminBadge';

// 投稿者が調整画面で位置・倍率を決めるときの枠の大きさ（保存済みのオフセットはこの座標系の px）
const FRAME_WIDTH = 800;
const FRAME_HEIGHT = 450;

/** GET /api/games/:id が返すゲーム情報。 */
interface Game {
  id: string;
  title: string;
  description: string;
  game_url: string;
  status: string;
  /** 処理中の進捗メッセージ（投稿者以外には null で返る）。 */
  processing_details: string | null;
  uploader_id: string; // ★ number から string (UUID) に修正
  created_at: string;
  /** 投稿者が調整画面で保存した拡大率・オフセット（通常表示時のみ使う）。 */
  scale: number;
  offset_x: number;
  offset_y: number;
  /** ゲーム本来の幅・高さ（px）。未設定なら偽値になる。 */
  native_width: number;
  native_height: number;
  /** 後処理（スキャン・展開・配置）の進み具合。処理中だけ入る。 */
  progress?: ContentProgress;
  /** リンク限定（共有リンクを知っている人だけが見られる）か */
  is_private?: boolean;
  /** 共有リンクのトークン（投稿者本人にだけ返る） */
  share_token?: string;
}

/** GET /api/profile/:id から投稿者名だけを使う。 */
interface Uploader {
  username: string;
}

/**
 * ゲームの詳細ページ。iframe でゲームを表示し、処理完了（public）までは状態をポーリングする。
 * 投稿者または管理者には編集・表示調整・削除の操作を表示する。
 */
const GameDetailPage = () => {
  const { id } = useParams<{ id: string }>();
  const location = useLocation();
  // アップロード直後の遷移では location.state で初期 status が渡される（無ければ 'unknown'）
  const initialStatus = (location.state as { initialStatus?: string })?.initialStatus || 'unknown';
  // 共有リンク（?share=）で開かれたときのトークン。詳細 API にそのまま渡す
  const shareToken = shareTokenFromSearch(location.search);

  const [game, setGame] = useState<Game | null>(null);
  const [uploader, setUploader] = useState<Uploader | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [currentStatus, setCurrentStatus] = useState<string>(initialStatus);
  const { user, token } = useAuth();
  const navigate = useNavigate();
  // ゲーム枠（実際の表示幅を測る・フルスクリーンにする対象。スマホでは 800px より狭くなる）
  const [frameEl, setFrameEl] = useState<HTMLDivElement | null>(null);
  const frameWidth = useElementWidth(frameEl, FRAME_WIDTH);
  // フルスクリーンの切り替え（使えない iPhone では疑似フルスクリーン）と、その間の倍率計算に使う画面の大きさ
  const { isFullscreen: fullscreenActive, isPseudoFullscreen, toggleFullscreen: handleToggleFullscreen, windowSize } = useFrameFullscreen(frameEl);

  // ゲーム情報を取得し、終端状態になるまで 3 秒ごとにポーリングする。
  // currentStatus が変わるたびに effect が再実行され、取得とポーリング設定をやり直す。
  useEffect(() => {
    let pollingInterval: number;

    // ゲーム情報を 1 回取得し、status に応じて投稿者情報の取得やポーリング停止を行う。
    const fetchGameStatus = async () => {
      if (!id) return;
      try {
        const gameRes = await axios.get(detailApiUrl('games', id, shareToken));
        const fetchedGame: Game = gameRes.data;
        setGame(fetchedGame);
        setCurrentStatus(fetchedGame.status);

        if (fetchedGame.status === 'public') {
          // 公開済み: 投稿者のプロフィールを取得してポーリングを止める
          const uploaderId = fetchedGame.uploader_id;
          if (uploaderId != null) {
            const uploaderRes = await axios.get(`/api/profile/${uploaderId}`);
            setUploader(uploaderRes.data);
          } else {
            console.error("uploaderId is null or undefined in the game response data.");
          }
          clearInterval(pollingInterval);
        } else if (['rejected', 'error', 'invalid', 'failed', 'quarantined'].includes(fetchedGame.status)) {
          // 失敗系の終端状態: エラーを表示してポーリングを止める
          setError(`ゲームの処理中にエラーが発生しました: ${fetchedGame.status}`);
          clearInterval(pollingInterval);
        }
      } catch (err) {
        setError('ゲーム詳細の読み込みに失敗しました。');
        console.error('Failed to fetch game details:', err);
        clearInterval(pollingInterval);
      } finally {
        setLoading(false);
      }
    };

    fetchGameStatus();

    // 終端状態でなければポーリングを開始する
    if (!['public', 'rejected', 'error', 'invalid', 'failed', 'quarantined'].includes(currentStatus)) {
      pollingInterval = window.setInterval(fetchGameStatus, 3000);
    }

    return () => clearInterval(pollingInterval);
  }, [id, currentStatus, shareToken]);

  /** 確認ダイアログの後、DELETE /api/games/:id でゲームを削除してトップページへ遷移する。 */
  const handleDelete = async () => {
    if (!window.confirm('本当にこのゲームを削除しますか？')) return;
    try {
      await axios.delete(`/api/games/${id}`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      alert('ゲームを削除しました。');
      navigate('/');
    } catch (err) {
      setError('ゲームの削除に失敗しました。');
    }
  };

  // 読み込み中・スキャン中・処理中は進み具合（progress があれば段階と %、無ければ status に応じた文言）を表示する
  if (loading || currentStatus === 'unknown' || currentStatus === 'scanning' || currentStatus === 'processing') {
    let message = 'ゲームを読み込み中...';
    if (currentStatus === 'scanning') {
      message = 'セキュリティスキャンを実行中...';
    } else if (currentStatus === 'processing') {
      message = game?.processing_details || 'ゲームファイルを準備中...';
    }
    return (
        <Container sx={{ mt: 1 }}>
          <ProcessingProgress progress={game?.progress} fallback={message} />
        </Container>
    );
  }

  if (error) return <Alert severity="error">{error}</Alert>;
  if (!game || game.status !== 'public') {
    return (
        <Container>
          <Alert severity="error">ゲームの読み込みに失敗しました。ステータス: {game?.status || '不明'}</Alert>
        </Container>
    );
  }

  // ★ 比較箇所を String() に変換して安全に比較するように修正
  // 投稿者本人または管理者のみ編集・削除できる（UI 上の表示制御。実際の権限はバックエンドで検証される）
  const canEdit = user && (String(user.userID) === String(game.uploader_id) || user.isAdmin);
  // 共有リンクの設定は投稿者本人だけ
  const isOwner = Boolean(user && String(user.userID).toLowerCase() === String(game.uploader_id).toLowerCase());

  // ゲーム本来のサイズ（未設定時は 960x600 とみなす）
  const nativeWidth = game.native_width || 960;
  const nativeHeight = game.native_height || 600;

  let transformStyle: string;

  if (fullscreenActive) {
    // フルスクリーン時: 画面に収まる最大倍率で中央表示する（保存済みの調整値は使わない）
    const scale = Math.min(windowSize.width / nativeWidth, windowSize.height / nativeHeight);
    transformStyle = `scale(${scale})`;
  } else {
    // 通常時: 800x450 の枠に収まる基準倍率に、保存済みの拡大率とオフセットを適用する。
    // 枠が 800px より狭い（スマホなど）ときは、見た目が同じになるよう全体を「枠幅 / 800」倍に縮める
    const fit = frameWidth / FRAME_WIDTH;
    const baseScale = Math.min(FRAME_WIDTH / nativeWidth, FRAME_HEIGHT / nativeHeight);
    const finalScale = baseScale * (game.scale || 1) * fit;
    transformStyle = `translate(${(game.offset_x || 0) * fit}px, ${(game.offset_y || 0) * fit}px) scale(${finalScale})`;
  }

  return (
      <Container maxWidth="xl">
        <Typography variant="h4" component="h1" gutterBottom sx={{ wordBreak: 'break-word' }}>
          {game.title}
        </Typography>

        {/* ゲーム枠: 通常は最大 800x450（16:9 のまま画面幅に合わせて縮む）、フルスクリーン時は画面全体に広げる */}
        <Paper
            ref={setFrameEl}
            elevation={3}
            sx={{
              width: '100%',
              maxWidth: FRAME_WIDTH,
              aspectRatio: `${FRAME_WIDTH} / ${FRAME_HEIGHT}`,
              mx: 'auto',
              mb: 3,
              overflow: 'hidden',
              position: 'relative',
              backgroundColor: '#000',
              display: 'flex',
              justifyContent: 'center',
              alignItems: 'center',
              '&:fullscreen': {
                width: '100%',
                height: '100%',
                maxWidth: '100%',
                aspectRatio: 'auto',
              },
              ...(isPseudoFullscreen && PSEUDO_FULLSCREEN_SX),
            }}
        >
          {/* 疑似フルスクリーン中はページ側のボタンが隠れるため、枠の中に終了ボタンを出す */}
          {isPseudoFullscreen && (
            <IconButton
              onClick={handleToggleFullscreen}
              aria-label="フルスクリーンを終了"
              sx={{ position: 'absolute', top: 8, right: 8, zIndex: 1, color: 'white', bgcolor: 'rgba(0,0,0,0.5)', '&:hover': { bgcolor: 'rgba(0,0,0,0.7)' } }}
            >
              <FullscreenExitIcon />
            </IconButton>
          )}
          {/* ゲーム本来のサイズで描画し、CSS transform で移動・拡縮する */}
          <Box
              sx={{
                width: `${nativeWidth}px`,
                height: `${nativeHeight}px`,
                transform: transformStyle,
                transformOrigin: 'center center',
                flexShrink: 0,
                transition: 'transform 0.3s ease-out',
              }}
          >
            <iframe
                key={game.id}
                src={game.game_url}
                title={game.title}
                style={{
                  width: '100%',
                  height: '100%',
                  border: 0,
                }}
                allow="fullscreen"
                allowFullScreen
            />
          </Box>
        </Paper>

        {/* 投稿者・投稿日と操作ボタン（編集・表示調整・フルスクリーン・削除） */}
        <Box sx={{ display: 'flex', flexWrap: 'wrap', justifyContent: 'space-between', alignItems: 'center', gap: 1, my: 2 }}>
          <Typography variant="subtitle1" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
            投稿者: {uploader?.username || 'Unknown User'}<AdminBadge userId={game.uploader_id} /> | 投稿日: {new Date(game.created_at).toLocaleDateString()}
          </Typography>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
            {canEdit && (
                <>
                  <Tooltip title="タイトル/説明/サムネイルを編集">
                    <IconButton component={RouterLink} to={`/edit-game/${game.id}`}>
                      <EditIcon />
                    </IconButton>
                  </Tooltip>
                  <Tooltip title="表示を調整 (ズーム/位置)">
                    <IconButton component={RouterLink} to={`/adjust-game/${game.id}`}>
                      <SettingsIcon />
                    </IconButton>
                  </Tooltip>
                </>
            )}
            <IconButton onClick={handleToggleFullscreen} title={fullscreenActive ? 'フルスクリーンを終了' : 'フルスクリーン'}>
              {fullscreenActive ? <FullscreenExitIcon /> : <FullscreenIcon />}

            </IconButton>
            {canEdit && (
                <Button variant="contained" color="error" onClick={handleDelete}>
                  削除
                </Button>
            )}
          </Box>
        </Box>
        <Typography variant="body1" sx={{ mt: 2, whiteSpace: 'pre-wrap' }}>
          {game.description}
        </Typography>
        {isOwner && (
            <ShareLinkPanel
                key={game.id}
                kind="games"
                id={game.id}
                initial={{ is_private: Boolean(game.is_private), share_token: game.share_token }}
            />
        )}
      </Container>
  );
};

export default GameDetailPage;