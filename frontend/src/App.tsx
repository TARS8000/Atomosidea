import type { ReactNode } from 'react';
import { BrowserRouter as Router, Routes, Route, Navigate, Outlet } from 'react-router-dom';
import { AuthProvider, useAuth } from './context/AuthContext';
import { MusicPlayerProvider } from './context/MusicPlayerContext';
import MusicMiniPlayer from './components/MusicMiniPlayer';
import Header from './components/Header';
import HomePage from './views/HomePage';
import LandingPage from './views/LandingPage';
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
import AuroraMusicPage from './views/AuroraMusicPage';
import AuroraGamePage from './views/AuroraGamePage';
import AuroraTeamPage from './views/AuroraTeamPage';
import AuroraSitePage from './views/AuroraSitePage';
import AuroraAdminPage from './views/AuroraAdminPage';
import AuroraContinuePage from './views/AuroraContinuePage';
import AuroraLoginReturnPage from './views/AuroraLoginReturnPage';
import AuroraLoginApprovePage from './views/AuroraLoginApprovePage';
import AuroraChoosePage from './views/AuroraChoosePage';
import IdTopPage from './views/IdTopPage';
import { isIdServer, useAuthConfig } from './api/authConfig';
import AuroraAppDocumentGuard from './components/AuroraAppDocumentGuard';
import { BackupBanner } from './components/BackupNotice';
import { AuroraMoveBanner } from './components/AuroraMoveNotice';
import { SiteClosingBanner } from './components/SiteNotice';
import { Box, CircularProgress, Container, CssBaseline, ThemeProvider } from '@mui/material';
import theme from './theme';

/**
 * ページの外枠（固定ヘッダーと、本文の Container）。紹介・作品一覧・詳細・投稿など、どのページもこの中に描く。
 */
function AppShell({ children, bare = false }: { children?: ReactNode; bare?: boolean }) {
  // bare：本文の Container を使わず、横幅いっぱいに描く（紹介ページ。帯の背景を端まで敷くため）
  if (bare) {
    return (
      <>
        <Header />
        <Box component="main" sx={{ pt: { xs: 7, sm: 8 } }}>
          {/* この鯖が閉じる予定の帯（Docs/AuroraLoginMove.md 6.4） */}
          <SiteClosingBanner bare />
          {children}
        </Box>
      </>
    );
  }
  return (
    <>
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
        {/* 管理者だけ：バックアップが無い・古いときの帯（Docs/AuroraLoginMove.md 3.6） */}
        <BackupBanner />
        {/* この鯖が閉じる予定の帯（管理者でない全員。Docs/AuroraLoginMove.md 6.4） */}
        <SiteClosingBanner />
        {/* 引っ越しの予約・付け替えの知らせ（Docs/AuroraLoginMove.md 4.5・4.8） */}
        <AuroraMoveBanner />
        {children ?? <Outlet />}
      </Container>
    </>
  );
}

/**
 * トップ（/）。ログインしていない人には紹介（LandingPage）、ログイン済みの人には今までどおり作品一覧を出す。
 * どちらもほかの画面と同じヘッダー・枠（AppShell）の中に描く。作品一覧はログインしていなくても /explore で見られる。
 */
function TopPage() {
  // ログイン状態は localStorage のトークンからすぐ決まる（読み込み中でもログイン済みの人を /about へ飛ばさない）
  const { isAuthenticated } = useAuth();
  const config = useAuthConfig();
  // ID 鯖か作品鯖かは設定を読むまで分からない（作品の一覧を一瞬でも読まないように待つ）
  if (!config) {
    return (
      <Box sx={{ pt: 16, display: 'flex', justifyContent: 'center' }}>
        <CircularProgress />
      </Box>
    );
  }
  // ID 鯖のトップは、コードの欄・作品鯖の一覧・許可した鯖の一覧（Docs/AuroraLoginIdServer.md 1.4）。紹介ページは無い
  if (isIdServer(config)) {
    if (!isAuthenticated) return <Navigate replace to="/login" />;
    return (
      <AppShell>
        <IdTopPage />
      </AppShell>
    );
  }
  if (!isAuthenticated) return <Navigate replace to="/about" />;
  return (
    <AppShell>
      <HomePage />
    </AppShell>
  );
}

/**
 * 作品の画面（作品・プロフィール・チーム・マイページ・紹介・ほかの鯖の作品）。ID 鯖ではルートごと外し、トップへ移す
 * （Docs/AuroraLoginIdServer.md 1.4。ログインのあとの /mypage などもトップへ来る）。設定を読むまでは何も描かない。
 */
function WorkOnly() {
  const config = useAuthConfig();
  if (!config) return null;
  if (isIdServer(config)) return <Navigate replace to="/" />;
  return <Outlet />;
}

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
            <Routes>
              {/* メインページ（作品一覧）。ログインしていない人は紹介ページ /about へ移す（URL も /about になる） */}
              <Route path="/" element={<TopPage />} />
              {/* 紹介ページ。ログインしていない人の / はここへ来る（ログイン済みはユーザーメニューの「Atmosidea について」から開く） */}
              <Route element={<WorkOnly />}>
                <Route path="/about" element={<AppShell bare><LandingPage /></AppShell>} />
              </Route>
              <Route element={<AppShell />}>
                {/* ID 鯖でも使う画面：ログイン・登録・セキュリティ設定・ほかの鯖へのログインの許可・Aurora-Link の設定（Docs/AuroraLoginIdServer.md 1.4） */}
                <Route path="/login" element={<LoginPage />} />
                <Route path="/register" element={<RegisterPage />} />
                {/* Google ログイン後のコールバック（ワンタイムコードをトークンに交換する） */}
                <Route path="/login/success" element={<LoginSuccessPage />} />
                <Route path="/settings/security" element={<SecuritySettingsPage />} />
                <Route path="/aurora/login-approve" element={<AuroraLoginApprovePage />} />
                {/* ID 鯖のログイン画面へ飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5）：continue は ID 鯖、login-return は作品鯖 */}
                <Route path="/aurora/continue" element={<AuroraContinuePage />} />
                <Route path="/aurora/login-return" element={<AuroraLoginReturnPage />} />
                <Route path="/aurora/choose" element={<AuroraChoosePage />} />
                <Route path="/admin/aurora" element={<AuroraAdminPage />} />
                {/* ここから下は作品の画面（ID 鯖では出さない） */}
                <Route element={<WorkOnly />}>
                {/* 作品一覧（ログインしていなくても見られる。ログイン済みの / と同じ中身） */}
                <Route path="/explore" element={<HomePage />} />
  {/* 投稿画面は /upload に統一し、旧 URL は type クエリ付きの /upload へリダイレクトする */}
  <Route path="/upload" element={<UnifiedUploadPage />} />
  <Route path="/upload-game" element={<Navigate replace to="/upload?type=game" />} />
  <Route path="/upload-static-site" element={<Navigate replace to="/upload?type=site" />} />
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
                <Route path="/mypage" element={<MyPage />} />
                <Route path="/edit-profile" element={<EditProfilePage />} />
                <Route path="/teams" element={<TeamListPage />} />
                <Route path="/teams/:token" element={<TeamDetailPage />} />
                {/* Aurora-Link（つながっている他の鯖の動画と、管理者の設定） */}
                <Route path="/aurora" element={<AuroraPage />} />
                <Route path="/aurora/:node/videos/:id" element={<AuroraVideoPage />} />
                <Route path="/aurora/:node/music/:id" element={<AuroraMusicPage />} />
                <Route path="/aurora/:node/games/:id" element={<AuroraGamePage />} />
                <Route path="/aurora/:node/sites/:id" element={<AuroraSitePage />} />
                <Route path="/aurora/:node/teams/:token" element={<AuroraTeamPage />} />
                </Route>
              </Route>
            </Routes>
            {/* 再生中の曲のバー（画面の下） */}
            <MusicMiniPlayer />
          </MusicPlayerProvider>
        </AuthProvider>
      </Router>
    </ThemeProvider>
  );
}

export default App;
