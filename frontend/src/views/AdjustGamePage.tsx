import { useState, useEffect } from 'react';
import { useElementWidth } from '../hooks/useElementWidth';
import { useParams, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { Container, Typography, Box, Alert, Paper, Button, Slider, Grid } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { ContentProgress } from '../api/progress';
import ProcessingProgress from '../components/ProcessingProgress';

/** GET /api/games/:id が返すゲーム情報のうち、表示調整画面で使う項目。 */
interface Game {
  id: string; // number から string に変更
  title: string;
  description: string;
  game_url: string;
  status: string;
  processing_details: string; // 追加
  /** 投稿者が保存した拡大率（基準倍率に掛ける係数）。 */
  scale: number;
  /** 表示位置の横方向オフセット（px）。 */
  offset_x: number;
  /** 表示位置の縦方向オフセット（px）。 */
  offset_y: number;
  /** ゲーム本来の幅（px）。未設定なら 0 などの偽値になる。 */
  native_width: number;
  /** ゲーム本来の高さ（px）。未設定なら 0 などの偽値になる。 */
  native_height: number;
  /** 後処理（スキャン・展開・配置）の進み具合。処理中だけ入る。 */
  progress?: ContentProgress;
}

/**
 * ゲームの表示倍率と位置（オフセット）を調整して保存するページ。
 * 800x450 の枠内に iframe でゲームを表示し、スライダーの値をリアルタイムにプレビューする。
 */
const AdjustGamePage = () => {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const { token } = useAuth();

  const [game, setGame] = useState<Game | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  // スライダーで編集中の調整値（保存済みの値で初期化される）
  const [scale, setScale] = useState(1.0);
  const [offsetX, setOffsetX] = useState(0);
  const [offsetY, setOffsetY] = useState(0);

  // プレビュー枠の実際の表示幅（スマホでは 800px より狭くなる）
  const [frameEl, setFrameEl] = useState<HTMLDivElement | null>(null);
  const frameWidth = useElementWidth(frameEl, 800);

  // ゲーム情報を取得し、公開状態（public）になるまで 2 秒ごとにポーリングする。
  useEffect(() => {
    // ID が無い場合は読み込み中表示のままにする
    if (!id) {
      setLoading(true);
      return;
    }

    let pollingInterval: number | null = null;

    // ポーリングを停止する（多重に呼ばれても安全）。
    const stopPolling = () => {
      if (pollingInterval) {
        clearInterval(pollingInterval);
        pollingInterval = null;
      }
    };

    // ゲーム情報を 1 回取得し、status に応じて状態更新とポーリング停止を行う。
    const fetchGame = async () => {
      try {
        const response = await axios.get(`/api/games/${id}`);
        const fetchedGame: Game = response.data;
        setGame(fetchedGame);

        if (fetchedGame.status === 'public') {
          // 公開済み: 保存済みの調整値をスライダーに反映して停止する
          setScale(fetchedGame.scale);
          setOffsetX(fetchedGame.offset_x);
          setOffsetY(fetchedGame.offset_y);
          setLoading(false);
          stopPolling();
        } else if (['error', 'failed', 'invalid', 'quarantined'].includes(fetchedGame.status)) {
          // 失敗系の終端状態: エラーを表示して停止する
          setError(`ゲーム処理に失敗しました: ${fetchedGame.processing_details || fetchedGame.status}`);
          setLoading(false);
          stopPolling();
        } else {
          // スキャン中・処理中など: 読み込み中表示のままポーリングを続ける
          setLoading(true);
        }
      } catch (err) {
        setError('ゲーム詳細の読み込みに失敗しました。');
        setLoading(false);
        stopPolling();
      }
    };

    fetchGame();
    pollingInterval = window.setInterval(fetchGame, 2000); // 2 秒ごとにポーリングする

    // アンマウント時や id 変更時にポーリングを止める
    return () => {
      stopPolling();
    };
  }, [id]);

  /** 現在の調整値を PUT /api/games/adjust/:id で保存し、詳細ページへ遷移する。 */
  const handleSave = async () => {
    try {
      await axios.put(
        `/api/games/adjust/${id}`,
        { scale, offset_x: offsetX, offset_y: offsetY },
        { headers: { Authorization: `Bearer ${token}` } }
      );
      alert('調整を保存しました！');
      navigate(`/games/${id}`);
    } catch (err) {
      setError('調整の保存に失敗しました。');
    }
  };

  // 読み込み中・処理中は進み具合を出す（progress があれば段階と %、無ければ processing_details）
  if (loading || (game && game.status === 'processing')) {
    let message = 'ゲームを準備中です...';
    if (game?.status === 'scanning') {
      message = 'セキュリティスキャンを実行中...';
    } else if (game?.processing_details) {
      message = game.processing_details;
    }
    return (
      <Container>
        <Typography variant="h5" align="center">ゲームを準備中です</Typography>
        <ProcessingProgress
          progress={game?.progress}
          fallback={message}
          hint="この処理には数分かかることがあります。終わると自動で調整画面に切り替わります。"
        />
      </Container>
    );
  }

  if (error) return <Alert severity="error">{error}</Alert>;
  if (!game) return <Alert severity="warning">ゲームが見つかりません。</Alert>;

  // プレビュー枠のサイズと、ゲーム本来のサイズ（未設定時は 960x720 とみなす）
  const targetDisplayWidth = 800;
  const targetDisplayHeight = 450;
  const nativeWidth = game.native_width || 960;
  const nativeHeight = game.native_height || 720;

  // 枠に収まる基準倍率（縦横比を保つ）に、ユーザー指定の拡大率を掛けた最終倍率を求める
  const baseScale = Math.min(
    targetDisplayWidth / nativeWidth,
    targetDisplayHeight / nativeHeight
  );
  // 枠が 800px より狭いときは、詳細ページと同じく全体を「枠幅 / 800」倍に縮めて表示する。
  // スライダーの値（保存する値）は 800x450 の座標系のまま扱う
  const fit = frameWidth / targetDisplayWidth;
  const finalIframeScale = baseScale * scale * fit;

  return (
    <Container maxWidth="lg">
      <Typography variant="h4" gutterBottom sx={{ wordBreak: 'break-word' }}>
        ゲーム表示の調整: {game.title}
      </Typography>
      <Typography paragraph>
        スライダーを使って、ゲームの表示倍率と位置を調整してください。800x450のフレーム内にゲームが完璧に収まるようにします。
      </Typography>

      {/* プレビュー枠: 最大 800x450（16:9 のまま画面幅に合わせて縮む）の黒背景。はみ出した部分は overflow: hidden で隠す */}
      <Paper
        ref={setFrameEl}
        elevation={3}
        sx={{
          width: '100%',
          maxWidth: targetDisplayWidth,
          aspectRatio: `${targetDisplayWidth} / ${targetDisplayHeight}`,
          mx: 'auto',
          mb: 3,
          overflow: 'hidden',
          position: 'relative',
          backgroundColor: '#000',
          display: 'flex',
          justifyContent: 'center',
          alignItems: 'center',
        }}
      >
        {/* ゲーム本来のサイズで描画し、CSS transform で移動・拡縮する */}
        <Box
          sx={{
            width: `${nativeWidth}px`,
            height: `${nativeHeight}px`,
            transform: `translate(${offsetX * fit}px, ${offsetY * fit}px) scale(${finalIframeScale})`,

            transformOrigin: 'center center',
            flexShrink: 0,
          }}
        >
          <iframe
            src={game.game_url}
            title="Game Preview"
            style={{
              width: '100%',
              height: '100%',
              border: 0,
            }}
          />
        </Box>
      </Paper>

      {/* 拡大率・横位置・縦位置の調整スライダー */}
      <Grid container spacing={4} alignItems="center">
        <Grid item xs={12} md={4}>
          <Typography gutterBottom>拡大率 (Scale)</Typography>
          <Slider
            value={scale}
            onChange={(_, newValue) => setScale(newValue as number)}
            min={0.5}
            max={2.0}
            step={0.01}
            valueLabelDisplay="auto"
          />
        </Grid>
        <Grid item xs={12} md={4}>
          <Typography gutterBottom>横位置 (Offset X)</Typography>
          <Slider
            value={offsetX}
            onChange={(_, newValue) => setOffsetX(newValue as number)}
            min={-200}
            max={200}
            step={1}
            valueLabelDisplay="auto"
          />
        </Grid>
        <Grid item xs={12} md={4}>
          <Typography gutterBottom>縦位置 (Offset Y)</Typography>
          <Slider
            value={offsetY}
            onChange={(_, newValue) => setOffsetY(newValue as number)}
            min={-200}
            max={200}
            step={1}
            valueLabelDisplay="auto"
          />
        </Grid>
      </Grid>

      <Box mt={4} display="flex" justifyContent="center">
        <Button variant="contained" color="primary" size="large" onClick={handleSave}>
          調整を保存
        </Button>
      </Box>
    </Container>
  );
};

export default AdjustGamePage;