import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Box, Button, Container, Link, Typography } from '@mui/material';
import type { Theme } from '@mui/material/styles';
import { Link as RouterLink } from 'react-router-dom';
import { useAuth } from '../context/AuthContext';

/**
 * 紹介ページ。ログインしていない人の / と、/about で出す（App.tsx。共通ヘッダーの下に、横幅いっぱいで描く）。
 *
 * 見た目はサイトのテーマ（theme.ts の色・文字・角丸・影）だけで作る。区切りはカードでなく、
 * 白（background.paper）と明るい灰色（background.default）の帯を交互に敷いて付ける。
 * 主役は「動画」「音楽」「Aurora-Link」の 3 つで、文と実際の画面を左右交互に置く。ほかの機能は一行ずつの一覧にまとめる。
 *
 * 画面の画像は public/landing/*.webp（PC 用と、スマホ用の縦長の 2 種類）。見本の作品を入れた一時的な環境で
 * 実際の画面を撮ったもので、実在の利用者の作品は写っていない。
 */

/** 実際の画面のスクリーンショット 1 枚（PC 用とスマホ用）。 */
interface Shot {
  name: string;
  alt: string;
  /** 画像の大きさ（PC 用・スマホ用。読み込む前から場所を取っておくため） */
  pc?: [number, number];
  sp?: [number, number];
}

const PC_SIZE: [number, number] = [1600, 898];
const SP_SIZE: [number, number] = [780, 1356];

/** スクリーンショット。スマホの幅では縦長のスマホ用の画像を、上の部分だけ見せる。 */
const Screenshot = ({ shot, eager = false }: { shot: Shot; eager?: boolean }) => (
  <Box
    component="picture"
    sx={{
      display: 'block',
      borderRadius: 2,
      overflow: 'hidden',
      border: 1,
      borderColor: 'divider',
      boxShadow: 4,
      bgcolor: 'background.default',
      maxHeight: { xs: 460, sm: 'none' },
    }}
  >
    <source media="(max-width: 599.95px)" srcSet={`/landing/${shot.name}-sp.webp`} width={(shot.sp ?? SP_SIZE)[0]} height={(shot.sp ?? SP_SIZE)[1]} />
    <Box
      component="img"
      src={`/landing/${shot.name}-pc.webp`}
      width={(shot.pc ?? PC_SIZE)[0]}
      height={(shot.pc ?? PC_SIZE)[1]}
      alt={shot.alt}
      loading={eager ? 'eager' : 'lazy'}
      decoding="async"
      sx={{ display: 'block', width: '100%', height: 'auto' }}
    />
  </Box>
);

/**
 * 画面に入ったときに一度だけ、少し下からふわっと出す。動きを減らす設定（prefers-reduced-motion）では動かさない。
 */
const Reveal = ({ children }: { children: ReactNode }) => {
  const ref = useRef<HTMLDivElement>(null);
  const [shown, setShown] = useState(true);
  useEffect(() => {
    const el = ref.current;
    if (!el || typeof IntersectionObserver === 'undefined') return;
    if (!window.matchMedia('(prefers-reduced-motion: no-preference)').matches) return;
    // すでに見えている位置なら隠さない（読み込んだ直後にちらつかせない）
    if (el.getBoundingClientRect().top < window.innerHeight) return;
    setShown(false);
    const io = new IntersectionObserver(
      (entries) => {
        if (entries.some((e) => e.isIntersecting)) {
          setShown(true);
          io.disconnect();
        }
      },
      { rootMargin: '0px 0px -12% 0px' },
    );
    io.observe(el);
    return () => io.disconnect();
  }, []);
  return (
    <Box
      ref={ref}
      sx={(theme: Theme) => ({
        opacity: shown ? 1 : 0,
        transform: shown ? 'none' : 'translateY(24px)',
        transition: theme.transitions.create(['opacity', 'transform'], { duration: 700, easing: theme.transitions.easing.easeOut }),
        '@media (prefers-reduced-motion: reduce)': { opacity: 1, transform: 'none', transition: 'none' },
      })}
    >
      {children}
    </Box>
  );
};

/** 主役の機能（文と画面を左右交互に置く）。 */
interface Feature {
  key: string;
  title: string;
  body: string;
  shot: Shot;
  link?: { to: string; label: string };
}

const FEATURES: Feature[] = [
  {
    key: 'video',
    title: '動画は、見る人の回線に合わせて',
    body: 'MP4 や WebM をそのまま投稿できます。画質ごとに変換して、見る人の回線に合わせて切り替えます。先にできた画質から公開されるので、長い動画でも待たされません。',
    shot: { name: 'video', pc: [1600, 766], sp: [780, 986], alt: '動画のページ。プレイヤーの下に、画質を「自動（1080p）」から選べるメニューがある' },
  },
  {
    key: 'music',
    title: '曲は、ページを移っても止まらない',
    body: 'MP3・FLAC・WAV などの音声とジャケット画像を投稿できます。再生中の曲は画面の下に残るので、ほかの作品を見ながら聴けます。',
    shot: { name: 'musicbar', alt: '作品一覧の音楽のタブ。画面の下に、再生中の曲のバーが出ている' },
  },
  {
    key: 'aurora',
    title: 'ほかの Atmosidea ともつながる',
    body: 'Atmosidea は自分で鯖を立てられます。Aurora-Link でつながった鯖の動画やゲーム、Web サイトも、ここから見られます。',
    shot: { name: 'aurora', alt: 'Aurora のページ。つながっている 3 台の鯖の名前と、それぞれの鯖の動画が並んでいる' },
    link: { to: '/aurora', label: 'つながっている鯖の作品を見る' },
  },
];

/** そのほかの機能（一行ずつ）。 */
const MORE: [string, string][] = [
  ['ゲーム', 'Unity の WebGL を ZIP で上げると、ブラウザで遊べます。'],
  ['Web サイト', 'HTML・CSS・JS をまとめた ZIP を、そのままサイトとして公開できます。'],
  ['チーム', '仲間を招待して、メンバーだけに見せる投稿ができます。'],
  ['マイページ', 'アイコン・背景・自己紹介と、自分の作品の一覧。'],
  ['リンク限定', '一覧に出さず、リンクを渡した人だけに見せられます。'],
  ['ログイン', 'Google アカウントでのログインと、二段階認証に対応しています。'],
];

/** 帯（横幅いっぱいの背景）。tone で白と明るい灰色を切り替える。 */
const Band = ({ tone, children, id }: { tone: 'paper' | 'default'; children: ReactNode; id?: string }) => (
  <Box component="section" id={id} sx={{ bgcolor: `background.${tone}`, py: { xs: 6, md: 11 } }}>
    <Container maxWidth="lg">{children}</Container>
  </Box>
);

// 見出しの大きさはテーマの文字の大きさを使い、スマホでは 1 段小さくする
// 日本語の見出しは「、」「。」のところでだけ折り返す（語の途中で切れないように）
const headingBreak = { wordBreak: 'keep-all', overflowWrap: 'anywhere' } as const;
const heroTitleSx = (t: Theme) => ({
  ...headingBreak,
  fontWeight: 700,
  fontSize: { xs: t.typography.h4.fontSize, md: t.typography.h3.fontSize },
  lineHeight: 1.3,
  letterSpacing: 0,
});
const sectionTitleSx = (t: Theme) => ({
  ...headingBreak,
  fontWeight: 700,
  fontSize: { xs: t.typography.h5.fontSize, md: t.typography.h4.fontSize },
  lineHeight: 1.4,
});

const LandingPage = () => {
  const { isAuthenticated } = useAuth();
  const exploreTo = isAuthenticated ? '/' : '/explore';

  // 主なボタン（1 つだけ）と、その下の控えめな案内
  const primary = isAuthenticated ? { to: '/upload', label: '作品を投稿する' } : { to: '/register', label: '無料で登録する' };
  const subLinks = isAuthenticated ? (
    <>
      <Link component={RouterLink} to="/mypage">マイページ</Link>
      {' ・ '}
      <Link component={RouterLink} to={exploreTo}>作品一覧</Link>
    </>
  ) : (
    <>
      アカウントがあれば <Link component={RouterLink} to="/login">ログイン</Link>
      {' ・ '}
      登録せずに <Link component={RouterLink} to={exploreTo}>作品を見てみる</Link>
    </>
  );

  return (
    <Box sx={{ overflowX: 'hidden' }}>
      {/* ===== ファーストビュー：見出しと、実際の作品一覧 ===== */}
      <Box sx={{ bgcolor: 'background.paper', pt: { xs: 5, md: 10 }, pb: { xs: 6, md: 12 } }}>
        <Container maxWidth="lg">
          <Box sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', md: '5fr 7fr' }, gap: { xs: 5, md: 8 }, alignItems: 'center' }}>
            <Box>
              <Typography component="h1" sx={heroTitleSx}>
                動画も、曲も、ゲームも。
                <br />
                つくったものを、ここで公開。
              </Typography>
              <Typography variant="subtitle1" color="text.secondary" sx={{ mt: 2.5, mb: 4, lineHeight: 1.9, maxWidth: 460 }}>
                Atmosidea は、作品を投稿して見てもらうためのサイトです。見るだけならログインはいりません。
              </Typography>
              <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={{ px: 4, width: { xs: '100%', sm: 'auto' } }}>
                {primary.label}
              </Button>
              <Typography variant="body2" color="text.secondary" sx={{ mt: 2 }}>
                {subLinks}
              </Typography>
            </Box>
            {/* PC では画面の右端へ少しはみ出させて、大きく見せる */}
            <Box sx={{ width: { md: 'calc(100% + 12vw)' } }}>
              <Screenshot eager shot={{ name: 'explore', alt: 'Atmosidea の作品一覧。動画・ゲーム・Web サイト・音楽の作品が、サムネイル付きで並んでいる' }} />
            </Box>
          </Box>
        </Container>
      </Box>

      {/* ===== 主役の機能：文と画面を左右交互に ===== */}
      {FEATURES.map((f, i) => {
        const flip = i % 2 === 1;
        return (
          <Band key={f.key} id={f.key} tone={i % 2 === 0 ? 'default' : 'paper'}>
            <Box sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', md: flip ? '7fr 5fr' : '5fr 7fr' }, gap: { xs: 4, md: 8 }, alignItems: 'center' }}>
              <Box sx={{ order: { md: flip ? 1 : 0 } }}>
                <Typography component="h2" sx={sectionTitleSx}>
                  {f.title}
                </Typography>
                <Typography color="text.secondary" sx={{ mt: 2, lineHeight: 1.9, maxWidth: 440 }}>
                  {f.body}
                </Typography>
                {f.link && (
                  <Link component={RouterLink} to={f.link.to} sx={{ display: 'inline-block', mt: 2.5, fontWeight: 500 }}>
                    {f.link.label}
                  </Link>
                )}
              </Box>
              <Reveal>
                <Screenshot shot={f.shot} />
              </Reveal>
            </Box>
          </Band>
        );
      })}

      {/* ===== そのほか：一行ずつ ===== */}
      <Band tone={FEATURES.length % 2 === 0 ? 'default' : 'paper'}>
        <Typography component="h2" sx={sectionTitleSx}>
          ほかにも
        </Typography>
        <Box
          component="dl"
          sx={{
            m: 0,
            mt: { xs: 3, md: 4 },
            display: 'grid',
            gridTemplateColumns: { xs: '1fr', md: '1fr 1fr' },
            columnGap: 8,
          }}
        >
          {MORE.map(([name, text]) => (
            <Box key={name} sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', sm: '7.5em 1fr' }, gap: { xs: 0.25, sm: 2 }, py: 2, borderTop: 1, borderColor: 'divider' }}>
              <Typography component="dt" sx={{ fontWeight: 700 }}>
                {name}
              </Typography>
              <Typography component="dd" color="text.secondary" sx={{ m: 0 }}>
                {text}
              </Typography>
            </Box>
          ))}
        </Box>
      </Band>

      {/* ===== 最後にもう一度 ===== */}
      <Band tone={FEATURES.length % 2 === 0 ? 'paper' : 'default'}>
        <Box sx={{ textAlign: 'center' }}>
          <Typography component="h2" sx={sectionTitleSx}>
            {isAuthenticated ? '次の作品を投稿する' : '最初の作品を投稿してみる'}
          </Typography>
          <Typography color="text.secondary" sx={{ mt: 1.5, mb: 4 }}>
            {isAuthenticated ? '動画・音楽・ゲーム・Web サイトを、同じ画面から投稿できます。' : '登録は無料です。Google アカウントでも始められます。'}
          </Typography>
          <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={{ px: 4, width: { xs: '100%', sm: 'auto' } }}>
            {primary.label}
          </Button>
          <Typography variant="body2" color="text.secondary" sx={{ mt: 2 }}>
            {subLinks}
          </Typography>
        </Box>
      </Band>
    </Box>
  );
};

export default LandingPage;
