import { BrowserRouter as Router, Routes, Route, Navigate } from 'react-router-dom';
import { AuthProvider } from './context/AuthContext';
import { MusicPlayerProvider } from './context/MusicPlayerContext';
import MusicMiniPlayer from './components/MusicMiniPlayer';
import Header from './components/Header';
import HomePage from './views/HomePage';
import AboutPage from './views/AboutPage';
import UnifiedUploadPage from './views/UnifiedUploadPage';
import LoginPage from './views/LoginPage';
import RegisterPage from './views/RegisterPage'; // インポートパスを修正済み
import VideoDetailPage from './views/VideoDetailPage';
import LoginSuccessPage from './views/LoginSuccessPage';
import GameDetailPage from './views/GameDetailPage';
import AdjustGamePage from './views/AdjustGamePage';
import EditGamePage from './views/EditGamePage';
import EditVideoPage from './views/EditVideoPage';
import MusicDetailPage from './views/MusicDetailPage';
import EditMusicPage from './views/EditMusicPage';
import MyPage from './views/MyPage';
import EditProfilePage from './views/EditProfilePage';
import StaticSiteDetailPage from './views/StaticSiteDetailPage';
import EditStaticSitePage from './views/EditStaticSitePage';
import TeamListPage from './views/TeamListPage';
import TeamDetailPage from './views/TeamDetailPage'; // 新しく追加したページをインポートする
import SecuritySettingsPage from './views/SecuritySettingsPage';
import AuroraPage from './views/AuroraPage';
import AuroraVideoPage from './views/AuroraVideoPage';
import AuroraGamePage from './views/AuroraGamePage';
import AuroraTeamPage from './views/AuroraTeamPage';
import AuroraSitePage from './views/AuroraSitePage';
import AuroraAdminPage from './views/AuroraAdminPage';
import AuroraAppDocumentGuard from './components/AuroraAppDocumentGuard';
import { Container, CssBaseline, ThemeProvider } from '@mui/material';
import theme from './theme';

/**
 * アプリのルートコンポーネント。テーマ・ルーター・認証コンテキストを組み立て、URL ごとのページを割り当てる。
 * AuthProvider は内部で useNavigate を使うため、Router の内側に置く必要がある。
 */
function App() {
  return (
    <ThemeProvider theme={theme}>
      <CssBaseline />
      <Router>
        <AuthProvider>
          {/* 音楽のプレイヤーはページの外に 1 つだけ置き、ページを移っても止めない（Docs/Music.md 10 章） */}
          <MusicPlayerProvider>
            {/* ほかの鯖のアプリのページは、SPA の中の移動でなく読み直して開く（CSP の frame-src。Docs/AuroraLink.md 4.13.10） */}
            <AuroraAppDocumentGuard />
            <Header />
            {/* ヘッダーは position="fixed" で本文に重なるため、上側に余白を取る（スマホはヘッダーが低いので少なめ）。
                各ページも Container を使うため、スマホでは内側の Container の左右余白を 0 にして二重の余白を避ける */}
            <Container
              component="main"
              sx={{
                pt: { xs: 9, sm: 12 },
                mb: 4,
                '& .MuiContainer-root': { px: { xs: 0, sm: 3 } },
              }}
            >
              <Routes>
                <Route path="/" element={<HomePage />} />
                {/* Atmosidea でできることの紹介（ログインしていない人には / の一覧の上にも出る） */}
                <Route path="/about" element={<AboutPage />} />
  {/* 投稿画面は /upload に統一し、旧 URL は type クエリ付きの /upload へリダイレクトする */}
  <Route path="/upload" element={<UnifiedUploadPage />} />
  <Route path="/upload-game" element={<Navigate replace to="/upload?type=game" />} />
  <Route path="/upload-static-site" element={<Navigate replace to="/upload?type=site" />} />
                <Route path="/login" element={<LoginPage />} />
                <Route path="/register" element={<RegisterPage />} />
                <Route path="/videos/:id" element={<VideoDetailPage />} />
                <Route path="/games/:id" element={<GameDetailPage />} />
                <Route path="/static-sites/:id" element={<StaticSiteDetailPage />} />
                <Route path="/adjust-game/:id" element={<AdjustGamePage />} />
                <Route path="/edit-game/:id" element={<EditGamePage />} />
                <Route path="/edit-video/:id" element={<EditVideoPage />} />
                <Route path="/edit-static-site/:id" element={<EditStaticSitePage />} /> {/* この行を追加 */}
                {/* 音楽の詳細（プレイヤー）と編集（Docs/Music.md 10 章） */}
                <Route path="/music/:id" element={<MusicDetailPage />} />
                <Route path="/edit-music/:id" element={<EditMusicPage />} />
                {/* Google ログイン後のコールバック（ワンタイムコードをトークンに交換する） */}
                <Route path="/login/success" element={<LoginSuccessPage />} />
                <Route path="/mypage" element={<MyPage />} />
                <Route path="/edit-profile" element={<EditProfilePage />} />
                <Route path="/settings/security" element={<SecuritySettingsPage />} />
                <Route path="/teams" element={<TeamListPage />} />
                <Route path="/teams/:token" element={<TeamDetailPage />} />
                {/* Aurora-Link（つながっている他の鯖の動画と、管理者の設定） */}
                <Route path="/aurora" element={<AuroraPage />} />
                <Route path="/aurora/:node/videos/:id" element={<AuroraVideoPage />} />
                <Route path="/aurora/:node/games/:id" element={<AuroraGamePage />} />
                <Route path="/aurora/:node/sites/:id" element={<AuroraSitePage />} />
                <Route path="/aurora/:node/teams/:token" element={<AuroraTeamPage />} />
                <Route path="/admin/aurora" element={<AuroraAdminPage />} />
              </Routes>
            </Container>
            {/* 再生中の曲のバー（画面の下） */}
            <MusicMiniPlayer />
          </MusicPlayerProvider>
        </AuthProvider>
      </Router>
    </ThemeProvider>
  );
}

export default App;