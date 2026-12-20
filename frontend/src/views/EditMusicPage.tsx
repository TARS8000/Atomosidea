import { useState, useEffect, useRef } from 'react';
import { useParams, useNavigate, Link as RouterLink } from 'react-router-dom';
import axios from 'axios';
import { Container, TextField, Button, Typography, Box, CircularProgress, Alert } from '@mui/material';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import { useAuth } from '../context/AuthContext';
import { AuroraSharePanel } from '../components/AuroraShareCheckbox';
import { AuroraShareDetail, auroraShareFromDetail } from '../api/auroraShare';

/** GET /api/music/:id のうち、この画面で使う項目（Docs/Music.md 8 章）。 */
interface MusicForEdit {
  id: string;
  title: string;
  artist: string;
  description: string;
  uploader_id: string;
  cover_path: string;
  cover_scanning: boolean;
}

// 入力の上限（API と同じ）
const MAX_TITLE = 255;
const MAX_ARTIST = 255;
const MAX_DESCRIPTION = 5000;
// 保存のあと詳細ページへ移るまでの時間（ミリ秒）。結果のメッセージを読めるようにする
const REDIRECT_DELAY_MS = 1500;
// ジャケット画像として受け付ける形式（API は先頭のバイトで判定する。ここは選ぶときの絞り込みだけ）
const COVER_ACCEPT = 'image/jpeg,image/png,image/gif,image/webp';

/** サーバーが返したジャケット画像のパスを、この曲の API の下（/api/music/...）のものだけ使う。 */
const musicApiPath = (path: string | null | undefined): string =>
  typeof path === 'string' && path.startsWith('/api/music/') ? path : '';

/** API の失敗を利用者向けの文にする。サーバーが {"error"} を返していればそれを使う。 */
const updateErrorMessage = (err: unknown, fallback: string): string => {
  if (!axios.isAxiosError(err)) return fallback;
  const status = err.response?.status;
  if (status === 413) return 'ジャケット画像が大きすぎます。';
  if (status === 415) return 'ジャケット画像は JPEG / PNG / GIF / WebP のどれかにしてください。';
  if (status === 403) return 'この曲を編集する権限がありません。';
  if (status === 404) return '曲が見つかりません。';
  const msg = (err.response?.data as { error?: string } | undefined)?.error;
  return typeof msg === 'string' && msg ? msg : fallback;
};

/**
 * 音楽の編集ページ（/edit-music/:id）。
 * 曲名（必須）・アーティスト・説明・ジャケット画像を変える。ジャケット画像は SFSP のスキャンを通るので、
 * 画像を送ったとき（202）は「確認中」と伝えてから詳細ページへ移る（詳細ページが確認の終わりを待って画像を出す）。
 * 投稿者本人と管理者だけが使える（実際の権限はバックエンドが確かめる）。
 */
const EditMusicPage = () => {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const { user, token } = useAuth();

  const [music, setMusic] = useState<MusicForEdit | null>(null);
  const [title, setTitle] = useState('');
  const [artist, setArtist] = useState('');
  const [description, setDescription] = useState('');
  // 新しく選んだジャケット画像（選んでいなければ null）と、そのプレビュー用の blob URL
  const [coverFile, setCoverFile] = useState<File | null>(null);
  const [previewUrl, setPreviewUrl] = useState('');
  // ファイル選択の input（同じファイルを選び直せるよう、取り消したら値を空にする）
  const fileInputRef = useRef<HTMLInputElement>(null);

  const [loading, setLoading] = useState(true);
  // 「ほかの鯖に見せる」の今の値と、選べるか（全体公開か）。読み込めるまで null
  const [auroraShare, setAuroraShare] = useState<AuroraShareDetail | null>(null);
  const [loadError, setLoadError] = useState('');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [success, setSuccess] = useState('');
  // 保存が済み、詳細ページへ移るのを待っているあいだ true（二重に送らない）
  const [saved, setSaved] = useState(false);
  // 保存のあと詳細ページへ移るタイマー（アンマウントで止める）
  const redirectTimerRef = useRef<number | undefined>(undefined);

  // --- 今の値を読み込んでフォームに入れる ---
  useEffect(() => {
    if (!id) return;
    let cancelled = false;
    setLoading(true);
    setLoadError('');
    axios
      .get<MusicForEdit>(`/api/music/${encodeURIComponent(id)}`, {
        headers: { Authorization: `Bearer ${token}` },
      })
      .then((res) => {
        if (cancelled) return;
        const data = res.data;
        setMusic(data);
        setTitle(data.title || '');
        setAuroraShare(auroraShareFromDetail(data));
        setArtist(data.artist || '');
        setDescription(data.description || '');
      })
      .catch((err) => {
        if (cancelled) return;
        console.error('Failed to fetch music:', err);
        setLoadError(
          axios.isAxiosError(err) && err.response?.status === 404
            ? '曲が見つからないか、閲覧する権限がありません。'
            : '曲の情報の読み込みに失敗しました。',
        );
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [id, token]);

  // プレビューの blob URL は、差し替え・アンマウントのときに解放する
  useEffect(() => {
    if (!previewUrl) return;
    return () => URL.revokeObjectURL(previewUrl);
  }, [previewUrl]);

  // アンマウントのときに、詳細ページへ移るタイマーを止める
  useEffect(() => () => window.clearTimeout(redirectTimerRef.current), []);

  /** ジャケット画像を選んだら、送るファイルとして持ち、プレビューを出す。 */
  const handleCoverChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    setCoverFile(file);
    setPreviewUrl(URL.createObjectURL(file));
    setError('');
  };

  /** 選んだジャケット画像を取り消す（今の画像に戻す）。 */
  const clearSelectedCover = () => {
    setCoverFile(null);
    setPreviewUrl('');
    if (fileInputRef.current) fileInputRef.current.value = '';
  };

  /** 保存の結果を出し、少し待ってから詳細ページへ移る。 */
  const finishAndRedirect = (message: string) => {
    setSuccess(message);
    setSaved(true);
    window.clearTimeout(redirectTimerRef.current);
    redirectTimerRef.current = window.setTimeout(() => navigate(`/music/${id}`), REDIRECT_DELAY_MS);
  };

  /** フォームを送る。PUT /api/music/:id に multipart で送り、画像ありなら 202（スキャン中）が返る。 */
  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!id || saving || saved) return;
    const trimmedTitle = title.trim();
    if (!trimmedTitle) {
      setError('曲名を入力してください。');
      return;
    }
    setSaving(true);
    setError('');
    setSuccess('');

    const formData = new FormData();
    formData.append('title', trimmedTitle);
    formData.append('artist', artist.trim());
    formData.append('description', description);
    if (coverFile) formData.append('cover', coverFile);

    try {
      const res = await axios.put(`/api/music/${encodeURIComponent(id)}`, formData, {
        headers: { Authorization: `Bearer ${token}` },
      });
      if (res.status === 202) {
        finishAndRedirect('保存しました。ジャケット画像を確認中です。確認が済むと表示されます。');
      } else {
        finishAndRedirect('保存しました。');
      }
    } catch (err) {
      console.error('Failed to update music:', err);
      setError(updateErrorMessage(err, '保存に失敗しました。'));
    } finally {
      setSaving(false);
    }
  };

  /** 確認のあと、DELETE /api/music/:id/cover でジャケット画像を消す。 */
  const handleDeleteCover = async () => {
    if (!id || !window.confirm('ジャケット画像を削除しますか？')) return;
    setSaving(true);
    setError('');
    setSuccess('');
    try {
      await axios.delete(`/api/music/${encodeURIComponent(id)}/cover`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      setMusic((prev) => (prev ? { ...prev, cover_path: '' } : prev));
      setSuccess('ジャケット画像を削除しました。');
    } catch (err) {
      console.error('Failed to delete cover:', err);
      setError(updateErrorMessage(err, 'ジャケット画像の削除に失敗しました。'));
    } finally {
      setSaving(false);
    }
  };

  if (loading) {
    return <CircularProgress />;
  }
  if (loadError || !music) {
    return (
      <Container maxWidth="sm">
        <Alert severity="error">{loadError || '曲が見つかりません。'}</Alert>
      </Container>
    );
  }

  // 投稿者本人と管理者だけが編集できる（表示だけ。実際の権限はバックエンドが確かめる）
  const canEdit = !!user && (String(user.userID) === String(music.uploader_id) || user.isAdmin);
  if (!canEdit) {
    return (
      <Container maxWidth="sm">
        <Alert severity="warning" sx={{ mb: 2 }}>この曲を編集できるのは、投稿者本人と管理者だけです。</Alert>
        <Button component={RouterLink} to={`/music/${music.id}`}>曲のページへ戻る</Button>
      </Container>
    );
  }

  const savedCoverUrl = musicApiPath(music.cover_path);
  const shownCoverUrl = previewUrl || savedCoverUrl;

  return (
    <Container maxWidth="sm">
      <Typography variant="h4" component="h1" gutterBottom>
        曲の情報を編集
      </Typography>
      <form onSubmit={handleSubmit}>
        <Box mb={2}>
          <TextField
            label="曲名"
            variant="outlined"
            fullWidth
            required
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            inputProps={{ maxLength: MAX_TITLE }}
          />
        </Box>
        <Box mb={2}>
          <TextField
            label="アーティスト"
            variant="outlined"
            fullWidth
            value={artist}
            onChange={(e) => setArtist(e.target.value)}
            inputProps={{ maxLength: MAX_ARTIST }}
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
            inputProps={{ maxLength: MAX_DESCRIPTION }}
            helperText={`${description.length} / ${MAX_DESCRIPTION}`}
          />
        </Box>

        {/* ジャケット画像。選んだ画像があればそのプレビュー、無ければ今の画像（それも無ければ音符の絵） */}
        <Box mb={2}>
          <Typography variant="subtitle1" gutterBottom>ジャケット画像</Typography>
          <Box
            sx={{
              width: 200,
              maxWidth: '100%',
              aspectRatio: '1 / 1',
              borderRadius: 2,
              overflow: 'hidden',
              bgcolor: 'grey.200',
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
              mb: 1,
            }}
          >
            {shownCoverUrl ? (
              <img
                src={shownCoverUrl}
                alt="ジャケット画像"
                style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }}
              />
            ) : (
              <MusicNoteIcon sx={{ fontSize: 72, color: 'grey.500' }} />
            )}
          </Box>
          {music.cover_scanning && !coverFile && (
            <Alert severity="info" sx={{ mb: 1 }}>前に送ったジャケット画像を確認中です。確認が済むと表示されます。</Alert>
          )}
          <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, alignItems: 'center' }}>
            <Button variant="contained" component="label" disabled={saving}>
              画像を選ぶ
              <input ref={fileInputRef} type="file" hidden accept={COVER_ACCEPT} onChange={handleCoverChange} />
            </Button>
            {coverFile ? (
              <Button variant="text" onClick={clearSelectedCover} disabled={saving}>選択を取り消す</Button>
            ) : (
              savedCoverUrl && (
                <Button variant="outlined" color="secondary" onClick={handleDeleteCover} disabled={saving}>
                  ジャケット画像を削除
                </Button>
              )
            )}
          </Box>
          {coverFile && (
            <Typography variant="body2" color="text.secondary" sx={{ mt: 1, wordBreak: 'break-all' }}>
              {coverFile.name}（保存すると確認のあとに差し替わります）
            </Typography>
          )}
        </Box>

        <Box sx={{ display: 'flex', gap: 1, flexWrap: 'wrap' }}>
          <Button type="submit" variant="contained" color="primary" disabled={saving || saved}>
            {saving ? <CircularProgress size={24} /> : '保存'}
          </Button>
          <Button component={RouterLink} to={`/music/${music.id}`} disabled={saving}>キャンセル</Button>
        </Box>
        {error && <Alert severity="error" sx={{ mt: 2 }}>{error}</Alert>}
        {success && <Alert severity="success" sx={{ mt: 2 }}>{success}</Alert>}
      </form>
      {/* ほかの鯖（Aurora-Link）にも見せる。その場で保存する（Aurora-Link が動いていない鯖では出ない） */}
      {auroraShare && id && (
        <AuroraSharePanel
          target={{ kind: 'music', id }}
          initial={auroraShare.initial}
          selectable={auroraShare.selectable}
          disabledReason={auroraShare.disabledReason}
        />
      )}
    </Container>
  );
};

export default EditMusicPage;
