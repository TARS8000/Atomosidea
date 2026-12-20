import type { ReactNode } from 'react';
import { Box, Button, Grid, Paper, Stack, Typography } from '@mui/material';
import { alpha } from '@mui/material/styles';
import { Link as RouterLink } from 'react-router-dom';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import GroupIcon from '@mui/icons-material/Group';
import AccountCircleIcon from '@mui/icons-material/AccountCircle';
import HubIcon from '@mui/icons-material/Hub';
import SecurityIcon from '@mui/icons-material/Security';
import SearchIcon from '@mui/icons-material/Search';
import { useAuth } from '../context/AuthContext';

/** 紹介する機能 1 つ。 */
interface Feature {
  key: string;
  icon: ReactNode;
  title: string;
  description: string;
  /** 押したときに開く画面 */
  to: string;
  /** ボタンの文言 */
  action: string;
  /** ログインが要る画面か（未ログインなら新規登録へ案内する） */
  needsLogin: boolean;
}

/**
 * 紹介する機能の一覧。実際にある画面・機能だけを書く（App.tsx のルートと各ページに対応）。
 * 動画・ゲーム・静的サイト・音楽は UnifiedUploadPage の種別（音楽の再生は MusicDetailPage と MusicMiniPlayer）、チームは TeamListPage・TeamDetailPage、
 * プロフィールは MyPage・EditProfilePage、Aurora-Link は AuroraPage、ログインまわりは LoginPage・SecuritySettingsPage。
 */
const FEATURES: Feature[] = [
  {
    key: 'video',
    icon: <VideocamIcon />,
    title: '動画',
    description: 'MP4・WebM の動画を投稿できます。再生は回線に合わせて画質を自動で切り替え、手動でも選べます。',
    to: '/upload?type=video',
    action: '動画を投稿',
    needsLogin: true,
  },
  {
    key: 'game',
    icon: <SportsEsportsIcon />,
    title: 'ゲーム',
    description: 'Unity WebGL で書き出したゲームを ZIP で上げると、ブラウザでそのまま遊べます。画面の位置や大きさも調整できます。',
    to: '/upload?type=game',
    action: 'ゲームを投稿',
    needsLogin: true,
  },
  {
    key: 'site',
    icon: <PublicIcon />,
    title: '静的サイト',
    description: 'HTML・CSS・JS をまとめた ZIP を上げると、Web サイトとして公開できます。',
    to: '/upload?type=site',
    action: 'サイトを公開',
    needsLogin: true,
  },
  {
    key: 'music',
    icon: <MusicNoteIcon />,
    title: '音楽',
    description: 'MP3・M4A・FLAC・WAV などの音声ファイルを投稿できます。ジャケット画像も付けられ、ページを移っても再生が止まりません。',
    to: '/upload?type=music',
    action: '音楽を投稿',
    needsLogin: true,
  },
  {
    key: 'search',
    icon: <SearchIcon />,
    title: '見る・探す',
    description: 'みんなの動画・ゲーム・サイト・音楽を、ログインしなくても見られます。キーワードでまとめて検索できます。',
    to: '/#contents',
    action: '作品を見る',
    needsLogin: false,
  },
  {
    key: 'team',
    icon: <GroupIcon />,
    title: 'チーム',
    description: 'チームを作って仲間を招待し、メンバーだけに見せる投稿ができます。公開・非公開や参加の承認も選べます。',
    to: '/teams',
    action: 'チームを見る',
    needsLogin: true,
  },
  {
    key: 'profile',
    icon: <AccountCircleIcon />,
    title: 'マイページ',
    description: 'アイコン・背景画像・自己紹介を設定できます。マイページで自分の投稿の編集や削除ができます。',
    to: '/mypage',
    action: 'マイページへ',
    needsLogin: true,
  },
  {
    key: 'aurora',
    icon: <HubIcon />,
    title: 'Aurora-Link',
    description: 'つながっているほかの Atmosidea の鯖で公開されている作品を、この画面から見られます（鯖の管理者が設定した場合）。',
    to: '/aurora',
    action: 'Aurora を見る',
    needsLogin: false,
  },
  {
    key: 'security',
    icon: <SecurityIcon />,
    title: '安全なログイン',
    description: 'Google アカウントでもログインできます。認証アプリを使った二段階認証も設定できます。',
    to: '/settings/security',
    action: 'セキュリティ設定',
    needsLogin: true,
  },
];

interface FeatureIntroProps {
  /**
   * 'home'：トップ（/）の一覧の上に出す（「作品を見る」は下の一覧へ移る）。
   * 'page'：紹介だけのページ（/about）。
   */
  variant?: 'home' | 'page';
}

/**
 * Atmosidea でできることを紹介する欄（ランディング）。
 * ログインが要る機能は、未ログインの人には新規登録へ案内する。
 */
const FeatureIntro = ({ variant = 'page' }: FeatureIntroProps) => {
  const { isAuthenticated } = useAuth();

  // トップでは「作品を見る」で下の一覧へスクロールする（同じページなので移動しない）
  const scrollToContents = (e: React.MouseEvent) => {
    const target = document.getElementById('contents');
    if (variant === 'home' && target) {
      e.preventDefault();
      target.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }
  };

  return (
    <Box component="section" aria-labelledby="feature-intro-title" sx={{ mb: { xs: 4, md: 6 } }}>
      {/* 見出しと主なボタン */}
      <Paper
        elevation={0}
        sx={(theme) => ({
          px: { xs: 2.5, sm: 4, md: 6 },
          py: { xs: 4, md: 6 },
          mb: { xs: 3, md: 4 },
          color: 'common.white',
          background: `linear-gradient(135deg, ${theme.palette.primary.main} 0%, ${theme.palette.primary.dark} 55%, ${theme.palette.secondary.main} 100%)`,
          borderRadius: 3,
        })}
      >
        <Typography
          id="feature-intro-title"
          component="h1"
          sx={{ fontWeight: 800, fontSize: { xs: '1.6rem', sm: '2.25rem', md: '2.75rem' }, lineHeight: 1.25, mb: 2 }}
        >
          動画・ゲーム・Web サイト・音楽を、
          <Box component="br" sx={{ display: { xs: 'none', sm: 'inline' } }} />
          ひとつの場所で公開しよう
        </Typography>
        <Typography sx={{ fontSize: { xs: '0.95rem', md: '1.1rem' }, opacity: 0.92, maxWidth: 640, mb: 3 }}>
          Atmosidea は、つくった作品を投稿して、みんなやチームの仲間と共有できるサイトです。
          ほかの Atmosidea の鯖ともつながれます。
        </Typography>
        <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5}>
          {isAuthenticated ? (
            <Button component={RouterLink} to="/upload" variant="contained" size="large"
              sx={{ bgcolor: 'common.white', color: 'primary.main', fontWeight: 700, '&:hover': { bgcolor: 'grey.100' } }}>
              作品を投稿する
            </Button>
          ) : (
            <>
              <Button component={RouterLink} to="/register" variant="contained" size="large"
                sx={{ bgcolor: 'common.white', color: 'primary.main', fontWeight: 700, '&:hover': { bgcolor: 'grey.100' } }}>
                無料で登録する
              </Button>
              <Button component={RouterLink} to="/login" variant="outlined" size="large"
                sx={{ color: 'common.white', borderColor: (t) => alpha(t.palette.common.white, 0.7), '&:hover': { borderColor: 'common.white', bgcolor: (t) => alpha(t.palette.common.white, 0.1) } }}>
                ログイン
              </Button>
            </>
          )}
          <Button component={RouterLink} to="/#contents" onClick={scrollToContents} size="large"
            sx={{ color: 'common.white', '&:hover': { bgcolor: (t) => alpha(t.palette.common.white, 0.1) } }}>
            作品を見る ↓
          </Button>
        </Stack>
      </Paper>

      {/* 機能の一覧 */}
      <Typography component="h2" variant="h5" sx={{ fontWeight: 700, mb: 2 }}>
        Atmosidea でできること
      </Typography>
      <Grid container spacing={{ xs: 1.5, sm: 2 }}>
        {FEATURES.map((f) => {
          // ログインが要る機能は、未ログインなら新規登録へ
          const locked = f.needsLogin && !isAuthenticated;
          const to = locked ? '/register' : f.to;
          const isContents = f.to === '/#contents';
          return (
            <Grid item key={f.key} xs={12} sm={6} md={4}>
              <Paper
                variant="outlined"
                sx={{ height: '100%', p: { xs: 2, sm: 2.5 }, display: 'flex', flexDirection: 'column' }}
              >
                <Stack direction="row" spacing={1.5} alignItems="center" sx={{ mb: 1 }}>
                  <Box
                    aria-hidden
                    sx={(theme) => ({
                      width: 40, height: 40, borderRadius: 2, flexShrink: 0,
                      display: 'flex', alignItems: 'center', justifyContent: 'center',
                      color: 'primary.main', bgcolor: alpha(theme.palette.primary.main, 0.1),
                    })}
                  >
                    {f.icon}
                  </Box>
                  <Typography component="h3" sx={{ fontWeight: 700, fontSize: '1.05rem' }}>
                    {f.title}
                  </Typography>
                </Stack>
                <Typography variant="body2" color="text.secondary" sx={{ flexGrow: 1, mb: 1.5 }}>
                  {f.description}
                </Typography>
                <Box>
                  <Button
                    component={RouterLink}
                    to={to}
                    onClick={isContents ? scrollToContents : undefined}
                    size="small"
                    sx={{ px: 0, minWidth: 0, fontWeight: 700 }}
                  >
                    {locked ? '登録して使う →' : `${f.action} →`}
                  </Button>
                </Box>
              </Paper>
            </Grid>
          );
        })}
      </Grid>
    </Box>
  );
};

export default FeatureIntro;
