import { useEffect, type ReactNode } from 'react';
import { Box, Button, Container, Stack, Typography } from '@mui/material';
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
import {
  AuroraMock,
  BRAND,
  GameMock,
  HeroMock,
  MusicMock,
  ProfileMock,
  ShareMock,
  SiteMock,
  TeamMock,
  VideoMock,
} from '../components/landing/LandingMocks';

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
  mock: ReactNode;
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
    mock: <VideoMock />,
  },
  {
    key: 'music',
    icon: <MusicNoteIcon />,
    name: '音楽',
    title: '曲を流したまま、サイトを歩ける。',
    body: 'MP3・M4A・FLAC・WAV などの音声ファイルを投稿できます。ジャケット画像も付けられます。',
    points: ['再生中の曲は画面の下のバーに残り、ページを移っても止まらない', 'アーティスト名を付けて、一覧や検索に出せる'],
    mock: <MusicMock />,
  },
  {
    key: 'game',
    icon: <SportsEsportsIcon />,
    name: 'ゲーム',
    title: 'ZIP を上げれば、ブラウザで遊べる。',
    body: 'Unity の WebGL で書き出したゲームを ZIP のまま投稿すると、そのままブラウザで遊べるページになります。',
    points: ['画面の位置や大きさをあとから調整できる', '全画面でも遊べる'],
    mock: <GameMock />,
  },
  {
    key: 'site',
    icon: <PublicIcon />,
    name: 'Web サイト',
    title: 'つくったサイトを、そのまま公開。',
    body: 'HTML・CSS・JavaScript をまとめた ZIP を上げると、自分の Web サイトとして公開できます。ポートフォリオや作品の紹介ページに。',
    points: ['サイトは作品ごとに分かれた場所で開く', 'タイトル・説明・サムネイルはあとから編集できる'],
    mock: <SiteMock />,
  },
  {
    key: 'team',
    icon: <GroupIcon />,
    name: 'チーム',
    title: '仲間とだけ、見せ合う場所。',
    body: 'チームを作って仲間を招待すると、メンバーだけに見える投稿ができます。チームを公開するか、参加を承認制にするかも選べます。',
    points: ['招待の URL で仲間を呼べる', '参加の申請を承認・拒否できる'],
    mock: <TeamMock />,
  },
  {
    key: 'profile',
    icon: <AccountCircleIcon />,
    name: 'マイページ',
    title: '自分の作品が、ひとつのページに。',
    body: 'アイコン・背景画像・自己紹介を設定できます。マイページから自分の投稿の編集や削除ができます。',
    points: ['アイコンは切り抜いて設定できる', '自分の投稿をまとめて一覧できる'],
    mock: <ProfileMock />,
  },
  {
    key: 'share',
    icon: <LinkIcon />,
    name: 'リンク限定共有',
    title: 'リンクを知っている人にだけ。',
    body: '作品を「リンク限定」にすると、一覧や検索には出さずに、共有リンクを渡した人だけに見せられます。',
    points: ['リンクはボタンひとつでコピー', 'リンクを作り直すと、前のリンクは使えなくなる'],
    mock: <ShareMock />,
  },
  {
    key: 'aurora',
    icon: <HubIcon />,
    name: 'Aurora-Link',
    title: 'ほかの鯖と、つながる。',
    body: 'Atmosidea は自分で鯖を立てられます。Aurora-Link でつながったほかの Atmosidea の鯖で公開されている動画・ゲーム・Web サイト・チームを、この画面から見られます。',
    points: ['つなぐ相手は鯖の管理者が招待コードで決める', '「自動公開モード」にした公開の鯖どうしは、招待コードなしでもつながれる'],
    mock: <AuroraMock />,
    link: { to: '/aurora', label: 'つながっている鯖の作品を見る' },
  },
];

/** ほかにもあること（小さく並べる） */
const EXTRAS = ['ログインしなくても作品を見られる', 'キーワードでまとめて検索', 'Google アカウントでログイン', '認証アプリで二段階認証', 'スマホでも見やすい'];

/** 白い塗りのボタン（濃い背景の上） */
const solidOnDark = {
  bgcolor: '#fff',
  color: BRAND.ink,
  fontWeight: 800,
  px: 3,
  boxShadow: '0 10px 30px -10px rgba(0,0,0,0.5)',
  '&:hover': { bgcolor: '#eef0fb' },
};
/** 枠だけのボタン（濃い背景の上） */
const outlineOnDark = {
  color: '#fff',
  fontWeight: 700,
  px: 3,
  borderColor: 'rgba(255,255,255,0.45)',
  '&:hover': { borderColor: '#fff', bgcolor: 'rgba(255,255,255,0.08)' },
};

/** 濃い背景の上のオーロラの光（飾り） */
const AuroraGlow = () => (
  <Box
    aria-hidden
    sx={{
      position: 'absolute',
      inset: 0,
      overflow: 'hidden',
      pointerEvents: 'none',
      '& > div': { position: 'absolute', borderRadius: '50%', filter: 'blur(60px)' },
    }}
  >
    <Box sx={{ width: '60%', height: '70%', left: '-15%', top: '-25%', bgcolor: 'rgba(85,108,214,0.55)' }} />
    <Box sx={{ width: '55%', height: '60%', right: '-10%', top: '10%', bgcolor: 'rgba(25,133,123,0.5)' }} />
    <Box sx={{ width: '40%', height: '40%', left: '30%', bottom: '-20%', bgcolor: 'rgba(124,92,196,0.35)' }} />
  </Box>
);

/** ロゴ（ヘッダーの「Atmosidea」と同じ文字に、オーロラの印を付けたもの） */
const Logo = ({ to }: { to: string }) => (
  <Box component={RouterLink} to={to} sx={{ display: 'inline-flex', alignItems: 'center', gap: 1, color: '#fff', textDecoration: 'none' }}>
    <Box aria-hidden sx={{ width: 22, height: 22, borderRadius: '7px', background: BRAND.aurora, boxShadow: '0 0 18px rgba(111,127,230,0.7)' }} />
    <Typography component="span" sx={{ fontWeight: 800, fontSize: '1.2rem', letterSpacing: 0.3 }}>
      Atmosidea
    </Typography>
  </Box>
);

/**
 * ランディングページ（紹介ページ）。ログインしていない人の / と、/about で出す。
 * 作品一覧（HomePage）のヘッダーや枠には乗せず、このページだけのデザインで描く（App.tsx）。
 * ログイン済みの人が /about を開いたときは、登録・ログインのボタンを「作品を見る」「マイページ」などに替える。
 */
const LandingPage = () => {
  const { isAuthenticated } = useAuth();

  // 一覧などから移ってきたときに、ページの途中から始まらないようにする
  useEffect(() => {
    window.scrollTo(0, 0);
  }, []);

  // ログインの有無で替えるボタン
  const primary = isAuthenticated ? { to: '/upload', label: '作品を投稿する' } : { to: '/register', label: 'はじめる（無料で登録）' };
  const secondary = isAuthenticated ? { to: '/mypage', label: 'マイページ' } : { to: '/login', label: 'ログイン' };
  // 作品一覧：ログイン済みならトップ（/）、まだなら /explore
  const exploreTo = isAuthenticated ? '/' : '/explore';

  return (
    <Box sx={{ bgcolor: '#fff', color: BRAND.ink, minHeight: '100vh', overflowX: 'hidden', pb: { xs: 10, sm: 0 } }}>
      {/* ===== ヒーロー ===== */}
      <Box component="header" sx={{ position: 'relative', bgcolor: BRAND.night, color: '#fff', pb: { xs: 9, md: 12 } }}>
        <AuroraGlow />
        <Container maxWidth="lg" sx={{ position: 'relative' }}>
          {/* 上のバー */}
          <Box component="nav" aria-label="サイト" sx={{ display: 'flex', alignItems: 'center', gap: 1, py: { xs: 1.5, sm: 2.5 } }}>
            <Logo to="/" />
            <Box sx={{ flex: 1 }} />
            <Button component={RouterLink} to={exploreTo} sx={{ color: 'rgba(255,255,255,0.85)', display: { xs: 'none', sm: 'inline-flex' } }}>
              作品を見る
            </Button>
            <Button component={RouterLink} to={secondary.to} sx={{ color: '#fff', minWidth: 0 }}>
              {secondary.label}
            </Button>
            <Button component={RouterLink} to={primary.to} variant="contained" sx={{ ...solidOnDark, px: 2, boxShadow: 'none', display: { xs: 'none', sm: 'inline-flex' } }}>
              {isAuthenticated ? '投稿する' : '登録'}
            </Button>
          </Box>

          <Box
            sx={{
              display: 'grid',
              gridTemplateColumns: { xs: '1fr', md: '1.05fr 1fr' },
              gap: { xs: 5, md: 6 },
              alignItems: 'center',
              pt: { xs: 3, md: 7 },
            }}
          >
            <Box>
              <Typography
                sx={{ display: 'inline-block', mb: 2, px: 1.5, py: 0.5, borderRadius: 5, fontSize: 12, fontWeight: 700, letterSpacing: 0.5, bgcolor: 'rgba(255,255,255,0.1)', border: '1px solid rgba(255,255,255,0.18)' }}
              >
                動画・音楽・ゲーム・Web サイト
              </Typography>
              <Typography
                component="h1"
                sx={{ fontWeight: 900, fontSize: { xs: '2.1rem', sm: '3rem', md: '3.6rem' }, lineHeight: 1.18, letterSpacing: '-0.01em', mb: 2.5 }}
              >
                つくったものを、
                <br />
                <Box component="span" sx={{ background: `linear-gradient(90deg, ${BRAND.indigoLight}, ${BRAND.tealLight})`, WebkitBackgroundClip: 'text', backgroundClip: 'text', color: 'transparent' }}>
                  ひとつの場所で。
                </Box>
              </Typography>
              <Typography sx={{ fontSize: { xs: '1rem', md: '1.15rem' }, lineHeight: 1.8, color: 'rgba(255,255,255,0.8)', maxWidth: 520, mb: 4 }}>
                Atmosidea は、つくった作品を投稿して、みんなやチームの仲間と共有できるサイトです。
                ほかの Atmosidea の鯖ともつながれます。
              </Typography>
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5} sx={{ maxWidth: { xs: 360, sm: 'none' } }}>
                <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={solidOnDark}>
                  {primary.label}
                </Button>
                <Button component={RouterLink} to={secondary.to} variant="outlined" size="large" sx={outlineOnDark}>
                  {secondary.label}
                </Button>
                <Button component={RouterLink} to={exploreTo} size="large" endIcon={<ArrowForwardIcon />} sx={{ color: '#fff', fontWeight: 700 }}>
                  作品を見てみる
                </Button>
              </Stack>
            </Box>
            <Box sx={{ px: { xs: 0.5, md: 0 }, pb: 3 }}>
              <HeroMock />
            </Box>
          </Box>
        </Container>
      </Box>

      {/* ===== 機能の目次 ===== */}
      <Box component="main">
        <Container maxWidth="lg" sx={{ position: 'relative', mt: { xs: -5, md: -6 } }}>
          <Box
            component="nav"
            aria-label="できること"
            sx={{
              display: 'grid',
              gridTemplateColumns: { xs: 'repeat(4, 1fr)', md: 'repeat(8, 1fr)' },
              gap: { xs: 0.5, sm: 1 },
              p: { xs: 1, sm: 1.5 },
              borderRadius: 3,
              bgcolor: '#fff',
              boxShadow: '0 20px 50px -20px rgba(14,19,48,0.35)',
              border: '1px solid rgba(14,19,48,0.06)',
            }}
          >
            {FEATURES.map((f) => (
              <Box
                key={f.key}
                component="a"
                href={`#${f.key}`}
                sx={{
                  display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 0.5, py: 1, borderRadius: 2,
                  color: BRAND.ink, textDecoration: 'none', fontSize: { xs: 11, sm: 12 }, fontWeight: 700, textAlign: 'center',
                  '& svg': { color: BRAND.indigo },
                  '&:hover': { bgcolor: 'rgba(85,108,214,0.07)' },
                }}
              >
                {f.icon}
                {f.name}
              </Box>
            ))}
          </Box>
        </Container>

        {/* ===== 機能ごとの節 ===== */}
        <Container maxWidth="lg" sx={{ pt: { xs: 6, md: 10 } }}>
          {FEATURES.map((f, i) => {
            const flip = i % 2 === 1;
            return (
              <Box
                key={f.key}
                id={f.key}
                component="section"
                aria-labelledby={`landing-${f.key}`}
                sx={{
                  display: 'grid',
                  gridTemplateColumns: { xs: '1fr', md: '1fr 1fr' },
                  gap: { xs: 3, md: 8 },
                  alignItems: 'center',
                  py: { xs: 5, md: 8 },
                  scrollMarginTop: 16,
                  borderTop: i ? '1px solid rgba(14,19,48,0.07)' : 'none',
                }}
              >
                <Box sx={{ order: { xs: 0, md: flip ? 1 : 0 } }}>
                  <Stack direction="row" alignItems="center" spacing={1} sx={{ mb: 1.5 }}>
                    <Typography sx={{ fontFamily: 'monospace', fontSize: 13, fontWeight: 700, color: BRAND.teal }}>
                      {String(i + 1).padStart(2, '0')}
                    </Typography>
                    <Box sx={{ width: 24, height: 1, bgcolor: 'rgba(14,19,48,0.2)' }} />
                    <Typography sx={{ fontSize: 13, fontWeight: 800, color: BRAND.indigo, letterSpacing: 0.5 }}>{f.name}</Typography>
                  </Stack>
                  <Typography id={`landing-${f.key}`} component="h2" sx={{ fontWeight: 900, fontSize: { xs: '1.55rem', sm: '2rem', md: '2.2rem' }, lineHeight: 1.3, mb: 2 }}>
                    {f.title}
                  </Typography>
                  <Typography sx={{ fontSize: { xs: '0.97rem', md: '1.05rem' }, lineHeight: 1.9, color: 'rgba(28,33,64,0.75)', mb: 2.5 }}>
                    {f.body}
                  </Typography>
                  <Box component="ul" sx={{ listStyle: 'none', p: 0, m: 0, mb: f.link ? 2.5 : 0 }}>
                    {f.points.map((p) => (
                      <Box component="li" key={p} sx={{ display: 'flex', gap: 1.25, alignItems: 'baseline', mb: 1, fontSize: '0.95rem', lineHeight: 1.6 }}>
                        <Box aria-hidden sx={{ width: 7, height: 7, borderRadius: '50%', flexShrink: 0, background: BRAND.aurora, transform: 'translateY(-2px)' }} />
                        {p}
                      </Box>
                    ))}
                  </Box>
                  {f.link && (
                    <Button component={RouterLink} to={f.link.to} endIcon={<ArrowForwardIcon />} sx={{ px: 0, fontWeight: 800 }}>
                      {f.link.label}
                    </Button>
                  )}
                </Box>
                <Box sx={{ order: { xs: 1, md: flip ? 0 : 1 }, position: 'relative' }}>
                  {/* 図の後ろの色の面（飾り） */}
                  <Box
                    aria-hidden
                    sx={{
                      position: 'absolute', inset: { xs: '8% -4% -6% 10%', md: '10% -6% -8% 14%' }, borderRadius: 5,
                      background: flip ? 'linear-gradient(135deg, rgba(25,133,123,0.12), rgba(63,193,176,0.04))' : 'linear-gradient(135deg, rgba(85,108,214,0.14), rgba(139,156,240,0.04))',
                    }}
                  />
                  <Box sx={{ position: 'relative', maxWidth: 520, mx: 'auto' }}>{f.mock}</Box>
                </Box>
              </Box>
            );
          })}
        </Container>

        {/* ===== そのほか ===== */}
        <Container maxWidth="lg" sx={{ pb: { xs: 6, md: 10 } }}>
          <Box sx={{ borderRadius: 4, p: { xs: 2.5, md: 4 }, bgcolor: '#f4f6f8' }}>
            <Typography component="h2" sx={{ fontWeight: 900, fontSize: { xs: '1.2rem', md: '1.4rem' }, mb: 2 }}>
              そのほかにも
            </Typography>
            <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1 }}>
              {EXTRAS.map((e) => (
                <Box key={e} sx={{ px: 1.75, py: 0.75, borderRadius: 5, bgcolor: '#fff', border: '1px solid rgba(14,19,48,0.08)', fontSize: '0.9rem', fontWeight: 600 }}>
                  {e}
                </Box>
              ))}
            </Box>
          </Box>
        </Container>

        {/* ===== 最後のボタン ===== */}
        <Box component="section" aria-labelledby="landing-cta" sx={{ position: 'relative', bgcolor: BRAND.night, color: '#fff', textAlign: 'center', py: { xs: 8, md: 12 }, overflow: 'hidden' }}>
          <AuroraGlow />
          <Container maxWidth="md" sx={{ position: 'relative' }}>
            <Typography id="landing-cta" component="h2" sx={{ fontWeight: 900, fontSize: { xs: '1.8rem', sm: '2.4rem', md: '2.8rem' }, lineHeight: 1.3, mb: 2 }}>
              {isAuthenticated ? (
                <>次の作品を、<br />ここに置こう。</>
              ) : (
                <>さあ、最初の作品を<br />公開しよう。</>
              )}
            </Typography>
            <Typography sx={{ color: 'rgba(255,255,255,0.75)', mb: 4, lineHeight: 1.8 }}>
              {isAuthenticated ? '動画・音楽・ゲーム・Web サイトを、まとめて投稿できます。' : '登録は無料です。Google アカウントなどですぐに始められます。'}
            </Typography>
            <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5} justifyContent="center" alignItems="center">
              <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={{ ...solidOnDark, width: { xs: '100%', sm: 'auto' }, maxWidth: 360 }}>
                {primary.label}
              </Button>
              <Button component={RouterLink} to={exploreTo} variant="outlined" size="large" sx={{ ...outlineOnDark, width: { xs: '100%', sm: 'auto' }, maxWidth: 360 }}>
                作品を見てみる
              </Button>
            </Stack>
          </Container>
        </Box>
      </Box>

      {/* ===== フッター ===== */}
      <Box component="footer" sx={{ bgcolor: '#090c20', color: 'rgba(255,255,255,0.6)', py: 4 }}>
        <Container maxWidth="lg" sx={{ display: 'flex', flexDirection: { xs: 'column', sm: 'row' }, alignItems: { xs: 'flex-start', sm: 'center' }, gap: 2 }}>
          <Logo to="/" />
          <Box component="nav" aria-label="フッター" sx={{ display: 'flex', flexWrap: 'wrap', gap: { xs: 2, sm: 3 }, ml: { sm: 'auto' }, '& a': { color: 'inherit', textDecoration: 'none', fontSize: 14, '&:hover': { color: '#fff' } } }}>
            <RouterLink to={exploreTo}>作品一覧</RouterLink>
            <RouterLink to="/aurora">Aurora</RouterLink>
            {isAuthenticated ? (
              <>
                <RouterLink to="/upload">投稿する</RouterLink>
                <RouterLink to="/mypage">マイページ</RouterLink>
              </>
            ) : (
              <>
                <RouterLink to="/login">ログイン</RouterLink>
                <RouterLink to="/register">新規登録</RouterLink>
              </>
            )}
          </Box>
        </Container>
      </Box>
    </Box>
  );
};

export default LandingPage;
