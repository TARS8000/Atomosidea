import { Dialog, DialogTitle, DialogContent, DialogContentText, DialogActions, Button, CircularProgress, Alert } from '@mui/material';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import { useNavigate } from 'react-router-dom';
import { useState } from 'react';

/** AccountDeletionModal の props。 */
interface AccountDeletionModalProps {
  open: boolean;
  onClose: () => void;
  userProvider: string; // 'local' または 'google'
  /** ID 鯖（作品を置かない鯖）で開いたとき。作品鯖の作品の扱いを書き添える（Docs/AuroraLoginIdServer.md 11 章の L-1-5） */
  idServer?: boolean;
}

/**
 * アカウント管理（削除）ダイアログ。認証方式に応じた説明を表示し、DELETE /api/auth/me でアカウントを削除する。
 */
const AccountDeletionModal = ({ open, onClose, userProvider, idServer = false }: AccountDeletionModalProps) => {
  const { token, logout } = useAuth();
  const navigate = useNavigate();
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  // 確認後にアカウント削除 API を呼び、成功したらログアウトして登録ページへ遷移する。
  const handleDeleteAccount = async () => {
    if (!window.confirm('本当にアカウントを削除しますか？この操作は元に戻せません。')) {
      return;
    }

    setLoading(true);
    setError('');
    try {
      await axios.delete('/api/auth/me', {
        headers: { Authorization: `Bearer ${token}` },
      });
      alert('アカウントが正常に削除されました。');
      // logout() は非同期で、ログアウト API の完了後に '/login' へ遷移する。
      // そのため直後の navigate('/register') は、後から '/login' への遷移で上書きされる。
      logout();
      navigate('/register'); // 登録ページ（またはログインページ）へリダイレクトする
    } catch (err) {
      if (axios.isAxiosError(err) && err.response) {
        setError(err.response.data.error || 'アカウントの削除に失敗しました。');
      } else {
        setError('アカウントの削除に失敗しました。');
      }
    } finally {
      setLoading(false);
    }
  };

  return (
    <Dialog open={open} onClose={onClose}>
      <DialogTitle>アカウント管理</DialogTitle>
      <DialogContent>
        <DialogContentText>
          {/* ローカルアカウントか、それ以外（Google 連携・provider 不明）かで説明文を切り替える */}
          {userProvider === 'local' ? (
            <>
              このアカウントを完全に削除します。この操作は元に戻せません。
              関連する全てのデータが削除されます。
            </>
          ) : userProvider === 'aurora' ? (
            <>
              ほかの鯖（ホーム鯖）のアカウントで入っている、この鯖でのアカウントを削除します。この鯖に投稿したものはすべて消え、元に戻せません。
              ホーム鯖のアカウントは消えません。削除したあとは、同じアカウントでこの鯖に入り直すことはできません。
            </>
          ) : (
            <>
              このアカウントはGoogleアカウントと連携しています。
              アプリ内のデータは削除されますが、Googleアカウントとの連携は解除されません。
              連携を完全に解除したい場合は、Googleアカウントの設定ページからAtmosideaへのアクセス許可を取り消してください。
            </>
          )}
        </DialogContentText>
        {idServer && (
          <Alert severity="warning" sx={{ mt: 2 }}>
            この ID 鯖のアカウントを消すと、このアカウントで入っていた作品鯖にも入れなくなります。
            作品鯖に置いた作品は、この ID 鯖からは消せません（作品鯖に残り、その作品鯖の決まりで扱われます）。
            作品も消したいときは、先にそれぞれの作品鯖で消してください。
          </Alert>
        )}
        {error && <Alert severity="error" sx={{ mt: 2 }}>{error}</Alert>}
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={loading}>閉じる</Button>
        <Button onClick={handleDeleteAccount} color="error" disabled={loading}>
          {loading ? <CircularProgress size={24} /> : 'アカウントを削除'}
        </Button>
      </DialogActions>
    </Dialog>
  );
};

export default AccountDeletionModal;