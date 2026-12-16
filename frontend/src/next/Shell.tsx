'use client';

/**
 * 画面の外枠（旧 App.tsx の中身）。テーマ・認証・ヘッダー・本文の Container を組み立て、
 * その中に Next.js のページ（children = RoutePage）を描く。
 *
 * このファイルは ClientRoot から ssr: false で読み込む（ブラウザだけで描く）。理由は ClientRoot.tsx のコメント。
 * ページのコンポーネントは全部ここから静的に import する（旧 SPA と同じく 1 つの束になり、ページを移っても
 * 部品の読み込み待ちで本文が一瞬消えることがない）。どの URL でどのページを出すかは、app/ 以下のフォルダ（Next.js の
 * ルーティング）が決め、RoutePage が名前でここの表から引く。
 */
import type { ComponentType, ReactNode } from 'react';
import { AuthProvider } from '../context/AuthContext';
import Header from '../components/Header';
import AuroraAppDocumentGuard from '../components/AuroraAppDocumentGuard';
import { Container, CssBaseline, ThemeProvider } from '@mui/material';
import theme from '../theme';
import HomePage from '../views/HomePage';
import UnifiedUploadPage from '../views/UnifiedUploadPage';
import LoginPage from '../views/LoginPage';
import RegisterPage from '../views/RegisterPage';
import VideoDetailPage from '../views/VideoDetailPage';
import LoginSuccessPage from '../views/LoginSuccessPage';
import GameDetailPage from '../views/GameDetailPage';
import AdjustGamePage from '../views/AdjustGamePage';
import EditGamePage from '../views/EditGamePage';
import EditVideoPage from '../views/EditVideoPage';
import MyPage from '../views/MyPage';
import EditProfilePage from '../views/EditProfilePage';
import StaticSiteDetailPage from '../views/StaticSiteDetailPage';
import EditStaticSitePage from '../views/EditStaticSitePage';
import TeamListPage from '../views/TeamListPage';
import TeamDetailPage from '../views/TeamDetailPage';
import SecuritySettingsPage from '../views/SecuritySettingsPage';
import AuroraPage from '../views/AuroraPage';
import AuroraVideoPage from '../views/AuroraVideoPage';
import AuroraGamePage from '../views/AuroraGamePage';
import AuroraSitePage from '../views/AuroraSitePage';
import AuroraAdminPage from '../views/AuroraAdminPage';
import type { PageName } from './pageNames';
import { PagesContext } from './pagesContext';

const PAGES: Record<PageName, ComponentType> = {
  home: HomePage,
  upload: UnifiedUploadPage,
  login: LoginPage,
  register: RegisterPage,
  videoDetail: VideoDetailPage,
  gameDetail: GameDetailPage,
  staticSiteDetail: StaticSiteDetailPage,
  adjustGame: AdjustGamePage,
  editGame: EditGamePage,
  editVideo: EditVideoPage,
  editStaticSite: EditStaticSitePage,
  loginSuccess: LoginSuccessPage,
  mypage: MyPage,
  editProfile: EditProfilePage,
  securitySettings: SecuritySettingsPage,
  teams: TeamListPage,
  teamDetail: TeamDetailPage,
  aurora: AuroraPage,
  auroraVideo: AuroraVideoPage,
  auroraGame: AuroraGamePage,
  auroraSite: AuroraSitePage,
  auroraAdmin: AuroraAdminPage,
};

/**
 * アプリの外枠。AuthProvider は内部で useNavigate を使う（Next.js の router はどこでも使えるので、旧 App.tsx の
 * <Router> は要らない）。
 */
export default function Shell({ children }: { children: ReactNode }) {
  return (
    <ThemeProvider theme={theme}>
      <CssBaseline />
      <AuthProvider>
        {/* ほかの鯖のアプリのページは、SPA の中の移動でなく読み直して開く（CSP の frame-src。Docs/AuroraLink.md 4.13.10） */}
        <AuroraAppDocumentGuard />
        <Header />
        {/* ヘッダーは position="fixed" で本文に重なるため、上側に余白（pt: 12）を取る */}
        <Container component="main" sx={{ pt: 12, mb: 4 }}>
          <PagesContext.Provider value={PAGES}>{children}</PagesContext.Provider>
        </Container>
      </AuthProvider>
    </ThemeProvider>
  );
}
