import { useState } from 'react';
import { AppBar, Toolbar, Typography, Button, Box, Avatar, Menu, MenuItem, ListItemText, IconButton, Divider, useTheme } from '@mui/material';
import { Link as RouterLink, useLocation, useNavigate } from 'react-router-dom';
import { markLoggedOut } from '../api/idLoginFlow';
import { useAuth } from '../context/AuthContext';
import UploadIcon from '@mui/icons-material/Upload';
import GroupIcon from '@mui/icons-material/Group';
import AccountDeletionModal from './AccountDeletionModal';
import axios from 'axios';
import { isAdminOnly, isIdServer, useAuthConfig } from '../api/authConfig';

/**
 * 画面上部に固定表示するヘッダー（ランディングページ以外。App.tsx の AppShell）。ログイン状態に応じて、ナビゲーションとユーザーメニュー、
 * またはログイン・新規登録ボタンを表示する。
 */
const Header = () => {
  const { isAuthenticated, user, logout, token } = useAuth();
  const navigate = useNavigate();
  const location = useLocation();
  const theme = useTheme();
  const [userMenuAnchorEl, setUserMenuAnchorEl] = useState<null | HTMLElement>(null);
  const [isAccountModalOpen, setIsAccountModalOpen] = useState(false);
  // admin_only の作品鯖では、この鯖で登録しないので「新規登録」を出さない（Docs/AuroraLoginIdServer.md 1.2）
  const config = useAuthConfig();
  const adminOnly = isAdminOnly(config);
  // ID 鯖では作品のメニュー（Aurora・アップロード・チーム・マイページ・プロフィール・紹介）を出さない（Docs/AuroraLoginIdServer.md 1.4）
  const idServer = isIdServer(config);

  // ユーザー名部分のクリックでメニューを開く（クリックした要素をメニューの表示位置の基準にする）。
  const handleUserMenu = (event: React.MouseEvent<HTMLElement>) => {
    setUserMenuAnchorEl(event.currentTarget);
  };

  // ユーザーメニューを閉じる。
  const handleClose = () => {
    setUserMenuAnchorEl(null);
  };

  // ログアウト API を呼び（失敗しても続行）、ローカルの認証状態を破棄してトップへ遷移する。
  // 注意: AuthContext の logout() もログアウト API を呼ぶため API が 2 回呼ばれ、logout() 内の navigate('/login') が後から実行される。
  const handleLogout = async () => {
    handleClose();
    // 自分からログアウトした：次の「ログイン」では、ID 鯖でも黙って入らずログイン画面を出す（Docs/AuroraLoginIdServer.md 1.5）
    markLoggedOut();
    try {
      await axios.post('/api/auth/logout', {}, {
        headers: { Authorization: `Bearer ${token}` },
      });
    } catch (error) {
      console.error("Logout failed", error);
    } finally {
      logout();
      navigate('/');
    }
  };

  // メニューを閉じて、アカウント管理ダイアログを開く。
  const handleOpenAccountModal = () => {
    handleClose();
    setIsAccountModalOpen(true);
  };

  // アカウント管理ダイアログを閉じる。
  const handleCloseAccountModal = () => {
    setIsAccountModalOpen(false);
  };

  return (
    <AppBar
      position="fixed"
      sx={{
        backgroundColor: 'rgba(255, 255, 255, 0.8)',
        backdropFilter: 'blur(8px)',
        boxShadow: 'none',
        borderBottom: (theme) => `1px solid ${theme.palette.divider}`,
      }}
      elevation={0}
    >
      {/* ボタンの日本語ラベルが途中で折り返されないようにする。スマホ・タブレットでは並びの間を少し空ける（PC は今までどおり） */}
      <Toolbar sx={{ gap: { xs: 1, md: 0 }, '& .MuiButton-root': { whiteSpace: 'nowrap', flexShrink: 0 } }}>
        <Typography
          variant="h6"
          component={RouterLink}
          to="/"
          sx={{
            flexGrow: 1,
            flexShrink: 0,
            textDecoration: 'none',
            color: 'text.primary',
            fontWeight: 700,
          }}
        >
          Atmosidea
          {idServer && (
            <Box component="span" sx={{ ml: 1, color: 'primary.main', fontWeight: 700 }}>
              ID
            </Box>
          )}
        </Typography>
        {/* Aurora-Link でつながっている他の鯖の動画（ログインしていなくても見られる） */}
        {!idServer && (
          <Button component={RouterLink} to="/aurora" sx={{ color: 'text.primary', mr: 1, minWidth: 0 }}>
            Aurora
          </Button>
        )}
        {/* ログイン済みならナビゲーションとユーザーメニュー、未ログインならログイン・新規登録ボタンを表示する */}
        {isAuthenticated && user ? (
          <Box sx={{ display: 'flex', alignItems: 'center', minWidth: 0 }}>
            {/* md 以上は文字付きボタンを並べる。スマホ・タブレットではアップロードをアイコンだけにし、
                チーム・マイページはユーザーメニューに入れる */}
            {!idServer && (<>
            <Button
              component={RouterLink}
              to="/upload"
              variant="outlined"
              startIcon={<UploadIcon />}
              sx={{ mr: 2, display: { xs: 'none', md: 'inline-flex' } }}
            >
              アップロード
            </Button>
            <IconButton
              component={RouterLink}
              to="/upload"
              color="primary"
              aria-label="アップロード"
              sx={{ mr: 1, display: { xs: 'inline-flex', md: 'none' } }}
            >
              <UploadIcon />
            </IconButton>
            <Button component={RouterLink} to="/teams" startIcon={<GroupIcon />} sx={{ mr: 2, color: 'text.primary', display: { xs: 'none', md: 'inline-flex' } }}>
              チーム
            </Button>

            <Button component={RouterLink} to="/mypage" sx={{ color: 'text.primary', mr: 2, display: { xs: 'none', md: 'inline-flex' } }}>マイページ</Button>
            </>)}
            
            {/* アイコンとユーザー名。クリックでユーザーメニューを開く */}
            <Box
              onClick={handleUserMenu}
              sx={{
                display: 'flex',
                alignItems: 'center',
                cursor: 'pointer',
                border: '1px solid',
                borderColor: 'divider',
                borderRadius: 1,
                p: 0.5,
                '&:hover': {
                  bgcolor: 'action.hover'
                }
              }}
            >
              <Avatar 
                src={user.iconUrl || '/default-icon.png'} 
                sx={{ 
                  width: 32, 
                  height: 32, 
                  bgcolor: theme.palette.grey[400],
                  border: `1px solid ${theme.palette.background.paper}`,
                  boxShadow: `0 0 0 1px ${theme.palette.grey[400]}`,
                }} 
              />
              {/* スマホではアイコンだけにする（ユーザー名はメニュー先頭に出す） */}
              <Typography
                noWrap
                sx={{ color: 'text.primary', ml: 1, mr: 0.5, maxWidth: 160, display: { xs: 'none', sm: 'block' } }}
              >
                {user.username}
              </Typography>
            </Box>
            {/* ユーザーメニュー（マイページ・プロフィール編集・アカウント管理・ログアウト） */}
            <Menu
              id="menu-appbar"
              anchorEl={userMenuAnchorEl}
              anchorOrigin={{
                vertical: 'bottom',
                horizontal: 'right',
              }}
              keepMounted
              transformOrigin={{
                vertical: 'top',
                horizontal: 'right',
              }}
              open={Boolean(userMenuAnchorEl)}
              onClose={handleClose}
              sx={{ mt: 1.5 }}
            >
              {/* スマホではヘッダーに出していないユーザー名・アップロード・チームをここに出す */}
              <MenuItem disabled sx={{ display: { xs: 'flex', sm: 'none' }, opacity: '1 !important' }}>
                <ListItemText primary={user.username} primaryTypographyProps={{ fontWeight: 700, noWrap: true }} />
              </MenuItem>
              <Divider sx={{ display: { xs: 'block', sm: 'none' } }} />
              {!idServer && [
                <MenuItem key="upload" component={RouterLink} to="/upload" onClick={handleClose} sx={{ display: { xs: 'flex', md: 'none' } }}>アップロード</MenuItem>,
                <MenuItem key="teams" component={RouterLink} to="/teams" onClick={handleClose} sx={{ display: { xs: 'flex', md: 'none' } }}>チーム</MenuItem>,
                <MenuItem key="mypage" component={RouterLink} to="/mypage" onClick={handleClose}>マイページ</MenuItem>,
                <MenuItem key="profile" component={RouterLink} to="/edit-profile" onClick={handleClose}>
                  <ListItemText>プロフィールを編集</ListItemText>
                </MenuItem>,
              ]}
              {idServer && (
                <MenuItem component={RouterLink} to="/" onClick={handleClose}>トップ</MenuItem>
              )}
              {idServer && (
                <MenuItem component={RouterLink} to="/settings/security" onClick={handleClose}>セキュリティ設定</MenuItem>
              )}
              <MenuItem onClick={handleOpenAccountModal}>アカウント管理</MenuItem>
              {user.auroraCanApprove && (
                <MenuItem component={RouterLink} to="/aurora/login-approve" onClick={handleClose}>ほかの鯖へのログインを許可</MenuItem>
              )}
              {user.isAdmin && (
                <MenuItem component={RouterLink} to="/admin/aurora" onClick={handleClose}>Aurora-Link の設定</MenuItem>
              )}
              <Divider />
              {/* 紹介ページ（ログイン前の / と同じランディング。ログイン済みなら自動では出さないので、ここから開く） */}
              {!idServer && <MenuItem component={RouterLink} to="/about" onClick={handleClose}>Atmosidea について</MenuItem>}
              <MenuItem onClick={handleLogout}>ログアウト</MenuItem>
            </Menu>
          </Box>
        ) : (
          <Box sx={{ display: 'flex', flexShrink: 0 }}>
            <Button component={RouterLink} to="/login" state={{ from: location.pathname + location.search }} sx={{ color: 'text.primary', minWidth: 0 }}>ログイン</Button>
            {!adminOnly && <Button component={RouterLink} to="/register" sx={{ color: 'text.primary', minWidth: 0 }}>新規登録</Button>}
          </Box>
        )}
      </Toolbar>
      {/* ユーザー情報がある場合のみダイアログを配置する。provider が不明なら空文字を渡す */}
      {user && (
        <AccountDeletionModal
          open={isAccountModalOpen}
          onClose={handleCloseAccountModal}
          userProvider={user.provider ?? ''}
          idServer={idServer}
        />
      )}
    </AppBar>
  );
};

export default Header;