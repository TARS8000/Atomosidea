import { useState, useEffect } from 'react';
import { useParams, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { Container, TextField, Button, Typography, Box, CircularProgress, Alert } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { AuroraSharePanel } from '../components/AuroraShareCheckbox';
import { AuroraShareDetail, auroraShareFromDetail } from '../api/auroraShare';
import UploadProgress, { useUploadProgress } from '../components/UploadProgress';

/** サムネイルのスキャン完了を待つ最大時間（ミリ秒）。超えたらタイムアウトとして reject する。 */
const MAX_POLL_MS = 120000;

/**
 * 動画のタイトル・説明・サムネイルを編集するページ。
 * サムネイルは SFSP のセキュリティスキャンを経て保存されるため、送信後にスキャン完了を待つ。
 */
const EditVideoPage = () => {
  const { id } = useParams();
  const [title, setTitle] = useState('');
  const [description, setDescription] = useState('');
  // 新しく選択されたサムネイル画像（未選択なら null）
  const [thumbnail, setThumbnail] = useState<File | null>(null);
  // サーバーに保存済みのサムネイル URL（動画 API では thumbnail_path という名前）
  const [existingThumbnailUrl, setExistingThumbnailUrl] = useState('');
  // 画面に表示中のサムネイル URL（選択直後はローカルの blob URL になる）
  const [thumbnailUrl, setThumbnailUrl] = useState('');
  const [loading, setLoading] = useState(true);
  // 「ほかの鯖に見せる」の今の値と、選べるか（全体公開か）。読み込めるまで null
  const [auroraShare, setAuroraShare] = useState<AuroraShareDetail | null>(null);
  const [updating, setUpdating] = useState(false);
  const [isScanningThumbnail, setIsScanningThumbnail] = useState(false);
  // サムネイルの送信の進み具合（送っている間だけ）
  const upload = useUploadProgress();
  const [error, setError] = useState('');
  const [success, setSuccess] = useState('');
  const navigate = useNavigate();
  const { token } = useAuth();

  // 初回表示時に現在の動画情報を取得してフォームに反映する。
  useEffect(() => {
    const fetchVideo = async () => {
      try {
        const response = await axios.get(`/api/videos/${id}`, {
          headers: { Authorization: `Bearer ${token}` },
        });
        setTitle(response.data.title);
        setAuroraShare(auroraShareFromDetail(response.data));
        setDescription(response.data.description);
        setExistingThumbnailUrl(response.data.thumbnail_path);
        setThumbnailUrl(response.data.thumbnail_path);
      } catch (err) {
        setError('ビデオ情報の取得に失敗しました。');
      } finally {
        setLoading(false);
      }
    };
    fetchVideo();
  }, [id, token]);

  /** ファイル選択時に、選んだ画像を保持してローカルプレビューを表示する。 */
  const handleThumbnailChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    if (e.target.files && e.target.files[0]) {
      const file = e.target.files[0];
      setThumbnail(file);
      setThumbnailUrl(URL.createObjectURL(file));
    }
  };

  /**
   * 2 秒ごとに動画情報を取得し、thumbnail_sfsp_job_id が空になった（スキャン処理が終わった）時点で
   * サムネイルの URL を返して解決する。タイムアウト・中断時は reject する。
   */
  const pollVideo = async (signal: AbortSignal): Promise<{ thumbnailUrl?: string }> => {
    return new Promise((resolve, reject) => {
      const startTime = Date.now();
      const pollInterval = setInterval(async () => {
        try {
          const videoRes = await axios.get(`/api/videos/${id}`, { signal });
          const video = videoRes.data;
          if (!video.thumbnail_sfsp_job_id) {
            clearInterval(pollInterval);
            resolve({ thumbnailUrl: video.thumbnail_path || existingThumbnailUrl });
          }
        } catch (err) {
          if (!axios.isCancel(err)) {
            console.error('Polling video failed:', err);
          }
        }
        // 最大待機時間を超えたらポーリングを止めて reject する（解決済みなら reject は無視される）
        if (Date.now() - startTime > MAX_POLL_MS) {
          clearInterval(pollInterval);
          reject(new Error('サムネイルアップロードの待機がタイムアウトしました。'));
        }
      }, 2000);

      // 中断（AbortController.abort）されたらポーリングを止めて reject する
      signal.addEventListener('abort', () => {
        clearInterval(pollInterval);
        reject(new Error('Polling aborted'));
      });
    });
  };

  /** フォーム送信時の処理。サムネイルがあれば PUT /api/videos/:id で送信し、スキャン完了を待ってから詳細ページへ遷移する。 */
  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setUpdating(true);
    setError('');
    setSuccess('');

    const controller = new AbortController();

    // 1. 送信するフォームデータを組み立てる
    const formData = new FormData();
    formData.append('title', title);
    formData.append('description', description);
    if (thumbnail) {
      formData.append('thumbnail', thumbnail);
    }

    try {
      let newThumbnailUrl = thumbnailUrl;

      // 2. サムネイルが選択されている場合のみ PUT を送り、スキャン中なら完了を待って新しい URL を得る
      if (thumbnail) {
        setIsScanningThumbnail(true);
        upload.start(thumbnail.size);
        const res = await axios.put(`/api/videos/${id}`, formData, {
          headers: {
            Authorization: `Bearer ${token}`,
          },
          signal: controller.signal,
          onUploadProgress: upload.axiosHandler(),
        });
        upload.reset();
        if (res.data.status === 'scanning') {
          const result = await pollVideo(controller.signal);
          if (result.thumbnailUrl) {
            newThumbnailUrl = result.thumbnailUrl;
          }
        } else if (res.data.thumbnail_path) {
          newThumbnailUrl = res.data.thumbnail_path;
        }
      }

      // 3. 書き込まれたばかりのサムネイルを先読みする（旧画像のブラウザキャッシュを
      // 避けるためにキャッシュバスターを付ける）。読み込みが終わるまでオーバーレイを
      // 表示したままにし、完全に準備できてから表示画像を差し替えることで、
      // 切り替え中に旧サムネイルが一瞬表示されないようにする。
      const bust = newThumbnailUrl.includes('?') ? '&' : '?';
      const freshUrl = newThumbnailUrl + bust + 't=' + Date.now();
      const preload = new Image();
      // 先読み完了（成功・失敗とも）で表示を切り替え、2 秒後に詳細ページへ遷移する
      const reveal = () => {
        setIsScanningThumbnail(false);
        setThumbnailUrl(freshUrl);
        setSuccess('ビデオ情報が更新されました。');
        setTimeout(() => navigate(`/videos/${id}`), 2000);
      };
      preload.onload = reveal;
      preload.onerror = reveal;
      preload.src = freshUrl;
    } catch (err) {
      if (!axios.isCancel(err)) {
        setError('更新に失敗しました。');
      }
      setIsScanningThumbnail(false);
    } finally {
      setUpdating(false);
      upload.reset();
    }
  };

  /** 確認ダイアログの後、DELETE /api/videos/:id/thumbnail でサムネイルを削除する。 */
  const handleDeleteThumbnail = async () => {
    if (!window.confirm('本当にサムネイルを削除しますか？')) {
      return;
    }
    setUpdating(true);
    try {
      await axios.delete(`/api/videos/${id}/thumbnail`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      setExistingThumbnailUrl('');
      setThumbnailUrl('');
      setSuccess('サムネイルが削除されました。');
    } catch (err) {
      setError('サムネイルの削除に失敗しました。');
    } finally {
      setUpdating(false);
    }
  };

  if (loading) {
    return <CircularProgress />;
  }

  return (
    <Container maxWidth="sm">
      <Typography variant="h4" component="h1" gutterBottom>
        ビデオ情報を編集
      </Typography>
      <form onSubmit={handleSubmit}>
        <Box mb={2}>
          <TextField
            label="タイトル"
            variant="outlined"
            fullWidth
            required
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
        </Box>
        <Box mb={2}>
          <TextField
            label="説明"
            variant="outlined"
            fullWidth
            multiline
            rows={4}
            value={description}
            onChange={(e) => setDescription(e.target.value)}
          />
        </Box>
        <Box mb={2}>
          <Button variant="contained" component="label">
            新しいサムネイルを選択
            <input type="file" hidden accept="image/*" onChange={handleThumbnailChange} />
          </Button>
          {thumbnail && <Typography sx={{ ml: 2, display: 'inline', wordBreak: 'break-all' }}>{thumbnail.name}</Typography>}
        </Box>
        {/* 表示中のサムネイル。スキャン中は画像の上に半透明のオーバーレイを重ねる */}
        {thumbnailUrl && (
          <Box mb={2}>
            <Typography variant="subtitle1">現在のサムネイル</Typography>
            <Box sx={{ position: 'relative', display: 'inline-block', maxWidth: '100%' }}>
              <img
                src={thumbnailUrl}
                alt="Thumbnail"
                style={{ maxWidth: '100%', height: 'auto', display: 'block' }}
              />
              {isScanningThumbnail && (
                <Box
                  sx={{
                    position: 'absolute',
                    inset: 0,
                    bgcolor: 'rgba(0,0,0,0.6)',
                    display: 'flex',
                    justifyContent: 'center',
                    alignItems: 'center',
                  }}
                >
                  <CircularProgress size={20} sx={{ color: 'white', mr: 1 }} />
                  <Typography variant="body2" sx={{ color: 'white' }}>{upload.progress ? 'アップロード中...' : 'セキュリティスキャン中...'}</Typography>
                </Box>
              )}
            </Box>
            <Button variant="outlined" color="secondary" onClick={handleDeleteThumbnail} sx={{ mt: 1 }}>
              サムネイルを削除
            </Button>
          </Box>
        )}
        {/* サムネイルの送信中は % と残り時間を出す（送り終えたらスキャン待ちの表示に変わる） */}
        <UploadProgress progress={upload.progress} label="サムネイルをアップロード中" waitingLabel="送信しました。受け付けを待っています…" />
        <Button type="submit" variant="contained" color="primary" disabled={updating}>
          {updating ? <CircularProgress size={24} /> : '更新'}
        </Button>
        {error && <Alert severity="error" sx={{ mt: 2 }}>{error}</Alert>}
        {success && <Alert severity="success" sx={{ mt: 2 }}>{success}</Alert>}
      </form>
      {/* ほかの鯖（Aurora-Link）にも見せる。その場で保存する（Aurora-Link が動いていない鯖では出ない） */}
      {auroraShare && id && (
        <AuroraSharePanel
          target={{ kind: 'video', id }}
          initial={auroraShare.initial}
          selectable={auroraShare.selectable}
          disabledReason={auroraShare.disabledReason}
        />
      )}
    </Container>
  );
};

export default EditVideoPage;
