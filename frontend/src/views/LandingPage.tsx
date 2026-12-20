import type { ReactNode } from 'react';
import { Avatar, Box, Button, Card, CardActions, CardContent, Chip, Container, Paper, Stack, Typography } from '@mui/material';
import { Link as RouterLink } from 'react-router-dom';
import ArrowForwardIcon from '@mui/icons-material/ArrowForward';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import GroupIcon from '@mui/icons-material/Group';
import AccountCircleIcon from '@mui/icons-material/AccountCircle';
import LinkIcon from '@mui/icons-material/Link';
import HubIcon from '@mui/icons-material/Hub';
import { useAuth } from '../context/AuthContext';

/** 紹介する機能 1 つ。 */
interface Feature {
  key: string;
  icon: ReactNode;
  /** 小さな見出し（機能の名前） */
  name: string;
  /** 大きな見出し */
  title: string;
  /** 説明（短く） */
  body: string;
  /** 箇条書き（実際にできることだけ） */
  points: string[];
  /** 節の終わりのリンク（ログインしていなくても開ける画面だけ） */
  link?: { to: string; label: string };
}

/**
 * 紹介する機能。実際にある画面・機能だけを書く（App.tsx のルートと各ページに対応）。
 * 動画・ゲーム・静的サイト・音楽は UnifiedUploadPage の種別（音楽の再生は MusicDetailPage と MusicMiniPlayer）、
 * チームは TeamListPage・TeamDetailPage、マイページは MyPage・EditProfilePage、リンク限定は ShareLinkPanel、
 * Aurora-Link は AuroraPage と AuroraAdminPage（Docs/AuroraLink.md）。
 */
const FEATURES: Feature[] = [
  {
    key: 'video',
    icon: <VideocamIcon />,
    name: '動画',
    title: '動画は、見る人の回線に合わせて。',
    body: 'MP4・WebM の動画を投稿すると、再生用に画質ごとに変換します。先にできた画質から見られるようになり、変換の進み具合も % で分かります。',
    points: ['画質は回線に合わせて自動で切り替え、手動でも選べる', 'サムネイル・説明を付けて、あとから編集できる'],
  },
  {
    key: 'music',
    icon: <MusicNoteIcon />,
    name: '音楽',
    title: '曲を流したまま、サイトを歩ける。',
    body: 'MP3・M4A・FLAC・WAV などの音声ファイルを投稿できます。ジャケット画像も付けられます。',
    points: ['再生中の曲は画面の下のバーに残り、ページを移っても止まらない', 'アーティスト名を付けて、一覧や検索に出せる'],
  },
  {
    key: 'game',
    icon: <SportsEsportsIcon />,
    name: 'ゲーム',
    title: 'ZIP を上げれば、ブラウザで遊べる。',
    body: 'Unity の WebGL で書き出したゲームを ZIP のまま投稿すると、そのままブラウザで遊べるページになります。',
    points: ['画面の位置や大きさをあとから調整できる', '全画面でも遊べる'],
  },
  {
    key: 'site',
    icon: <PublicIcon />,
    name: 'Web サイト',
    title: 'つくったサイトを、そのまま公開。',
    body: 'HTML・CSS・JavaScript をまとめた ZIP を上げると、自分の Web サイトとして公開できます。ポートフォリオや作品の紹介ページに。',
    points: ['サイトは作品ごとに分かれた場所で開く', 'タイトル・説明・サムネイルはあとから編集できる'],
  },
  {
    key: 'team',
    icon: <GroupIcon />,
    name: 'チーム',
    title: '仲間とだけ、見せ合う場所。',
    body: 'チームを作って仲間を招待すると、メンバーだけに見える投稿ができます。チームを公開するか、参加を承認制にするかも選べます。',
    points: ['招待の URL で仲間を呼べる', '参加の申請を承認・拒否できる'],
  },
  {
    key: 'profile',
    icon: <AccountCircleIcon />,
    name: 'マイページ',
    title: '自分の作品が、ひとつのページに。',
    body: 'アイコン・背景画像・自己紹介を設定できます。マイページから自分の投稿の編集や削除ができます。',
    points: ['アイコンは切り抜いて設定できる', '自分の投稿をまとめて一覧できる'],
  },
  {
    key: 'share',
    icon: <LinkIcon />,
    name: 'リンク限定共有',
    title: 'リンクを知っている人にだけ。',
    body: '作品を「リンク限定」にすると、一覧や検索には出さずに、共有リンクを渡した人だけに見せられます。',
    points: ['リンクはボタンひとつでコピー', 'リンクを作り直すと、前のリンクは使えなくなる'],
  },
  {
    key: 'aurora',
    icon: <HubIcon />,
    name: 'Aurora-Link',
    title: 'ほかの鯖と、つながる。',
    body: 'Atmosidea は自分で鯖を立てられます。Aurora-Link でつながったほかの Atmosidea の鯖で公開されている動画・ゲーム・Web サイト・チームを、この画面から見られます。',
    points: ['つなぐ相手は鯖の管理者が招待コードで決める', '「自動公開モード」にした公開の鯖どうしは、招待コードなしでもつながれる'],
    link: { to: '/aurora', label: 'つながっている鯖の作品を見る' },
  },
];

/** ほかにもあること（小さく並べる） */
const EXTRAS = ['ログインしなくても作品を見られる', 'キーワードでまとめて検索', 'Google アカウントでログイン', '認証アプリで二段階認証', 'スマホでも見やすい'];

// カードは作品一覧（HomePage）のカードと同じ影。押せないカードなので、テーマの「ホバーで拡大」は止める
const CARD_SX = { height: '100%', display: 'flex', flexDirection: 'column', boxShadow: 1, '&:hover': { transform: 'none', boxShadow: 1 } } as const;

/**
 * 紹介ページ。ログインしていない人の / と、/about で出す。
 * ほかの画面と同じヘッダー・枠（App.tsx の AppShell）の中に、テーマの色・文字・カード・ボタンだけで描く（独自の色や大きさは持ち込まない）。
 * ログイン済みの人が /about を開いたときは、登録・ログインのボタンを「作品を投稿する」「マイページ」に替える。
 */
const LandingPage = () => {
  const { isAuthenticated } = useAuth();

  // ログインの有無で替えるボタン
  const primary = isAuthenticated ? { to: '/upload', label: '作品を投稿する' } : { to: '/register', label: 'はじめる（無料で登録）' };
  const secondary = isAuthenticated ? { to: '/mypage', label: 'マイページ' } : { to: '/login', label: 'ログイン' };
  // 作品一覧：ログイン済みならトップ（/）、まだなら /explore
  const exploreTo = isAuthenticated ? '/' : '/explore';

  const buttons = (
    <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5}>
      <Button component={RouterLink} to={primary.to} variant="contained" size="large">
        {primary.label}
      </Button>
      <Button component={RouterLink} to={secondary.to} variant="outlined" size="large">
        {secondary.label}
      </Button>
      <Button component={RouterLink} to={exploreTo} size="large" endIcon={<ArrowForwardIcon />}>
        作品を見てみる
      </Button>
    </Stack>
  );

  return (
    <Container maxWidth="lg">
      <Box sx={{ my: { xs: 2, sm: 4 } }}>
        {/* 見出しと主なボタン */}
        <Paper sx={{ p: { xs: 2.5, sm: 4 }, mb: 4, boxShadow: 1 }}>
          <Typography variant="h4" component="h1" gutterBottom>
            つくったものを、ひとつの場所で。
          </Typography>
          <Typography color="text.secondary" sx={{ mb: 3, maxWidth: 640 }}>
            Atmosidea は、動画・音楽・ゲーム・Web サイトを投稿して、みんなやチームの仲間と共有できるサイトです。
            ほかの Atmosidea の鯖ともつながれます。
          </Typography>
          {buttons}
        </Paper>

        {/* 機能ごとのカード */}
        <Typography variant="h5" component="h2" gutterBottom>
          Atmosidea でできること
        </Typography>
        <Box sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', sm: 'repeat(2, 1fr)', md: 'repeat(3, 1fr)' }, gap: 2, mb: 4 }}>
          {FEATURES.map((f) => (
            <Card key={f.key} id={f.key} component="section" aria-labelledby={`landing-${f.key}`} sx={CARD_SX}>
              <CardContent sx={{ flexGrow: 1 }}>
                <Stack direction="row" spacing={1.5} alignItems="center" sx={{ mb: 1.5 }}>
                  <Avatar sx={{ bgcolor: 'primary.main' }}>{f.icon}</Avatar>
                  <Box sx={{ minWidth: 0 }}>
                    <Typography variant="body2" color="primary">
                      {f.name}
                    </Typography>
                    <Typography id={`landing-${f.key}`} variant="h6" component="h3">
                      {f.title}
                    </Typography>
                  </Box>
                </Stack>
                <Typography variant="body2" color="text.secondary" sx={{ mb: 1.5 }}>
                  {f.body}
                </Typography>
                <Box component="ul" sx={{ m: 0, pl: 2.5 }}>
                  {f.points.map((p) => (
                    <Typography key={p} component="li" variant="body2" sx={{ mb: 0.5 }}>
                      {p}
                    </Typography>
                  ))}
                </Box>
              </CardContent>
              {f.link && (
                <CardActions>
                  <Button component={RouterLink} to={f.link.to} size="small" endIcon={<ArrowForwardIcon />}>
                    {f.link.label}
                  </Button>
                </CardActions>
              )}
            </Card>
          ))}
        </Box>

        {/* そのほか */}
        <Typography variant="h5" component="h2" gutterBottom>
          そのほかにも
        </Typography>
        <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mb: 4 }}>
          {EXTRAS.map((e) => (
            <Chip key={e} label={e} variant="outlined" sx={{ bgcolor: 'background.paper' }} />
          ))}
        </Box>

        {/* 最後のボタン */}
        <Paper sx={{ p: { xs: 2.5, sm: 4 }, boxShadow: 1 }}>
          <Typography variant="h5" component="h2" gutterBottom>
            {isAuthenticated ? '次の作品を、ここに置こう。' : 'さあ、最初の作品を公開しよう。'}
          </Typography>
          <Typography color="text.secondary" sx={{ mb: 3 }}>
            {isAuthenticated ? '動画・音楽・ゲーム・Web サイトを、まとめて投稿できます。' : '登録は無料です。Google アカウントなどですぐに始められます。'}
          </Typography>
          {buttons}
        </Paper>
      </Box>
    </Container>
  );
};

export default LandingPage;
