import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Box, Button, Container, Link, Typography } from '@mui/material';
import type { Theme } from '@mui/material/styles';
import { Link as RouterLink } from 'react-router-dom';
import { useAuth } from '../context/AuthContext';

/**
 * 紹介ページ。ログインしていない人の / と、/about で出す（App.tsx。共通ヘッダーの下に、横幅いっぱいで描く）。
 *
 * 見た目はサイトのテーマ（theme.ts の色・文字・角丸）だけで作り、背景もほかの画面と同じ明るい灰色にする。
 * 区切りはカードや帯の色でなく、余白と文字の大きさの強弱で付ける。
 * いちばん大きく見せるのは Aurora-Link（ほかの鯖とつながる。Atmosidea にしかない所）。次に動画と音楽を、
 * 文と実際の画面を左右に置いて見せる。ほかの機能は一行ずつの一覧にまとめる。
 *
 * 画面の画像は public/landing/*.webp（PC 用と、スマホ用の縦長の 2 種類）。見本の作品を入れた一時的な環境で
 * 実際の画面を撮ったもので、実在の利用者の作品は写っていない。
 */

/** 実際の画面のスクリーンショット 1 枚（PC 用とスマホ用）。 */
interface Shot {
  name: string;
  alt: string;
  /** 画像の大きさ（PC 用・スマホ用。読み込む前から場所を取っておくため） */
  pc: [number, number];
  sp: [number, number];
}


/** スクリーンショット。スマホの幅ではスマホ用の画像（カードが 2 列の狭い幅で撮ったもの）を出す。 */
const Screenshot = ({ shot, eager = false }: { shot: Shot; eager?: boolean }) => (
  <Box
    component="picture"
    sx={{
      display: 'block',
      borderRadius: 2,
      overflow: 'hidden',
      border: 1,
      borderColor: 'divider',
      bgcolor: 'background.default',
    }}
  >
    <source media="(max-width: 599.95px)" srcSet={`/landing/${shot.name}-sp.webp`} width={shot.sp[0]} height={shot.sp[1]} />
    <Box
      component="img"
      src={`/landing/${shot.name}-pc.webp`}
      width={shot.pc[0]}
      height={shot.pc[1]}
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

/**
 * 日本語の見出しを、語の途中で折り返さないように句ごとに分けて出す（句の中では折り返さず、句と句の間で折り返す）。
 */
const Phrases = ({ parts }: { parts: string[] }) => (
  <>
    {parts.map((t) => (
      <Box key={t} component="span" sx={{ display: 'inline-block' }}>
        {t}
      </Box>
    ))}
  </>
);

/** 文と画面を左右に置く機能。 */
interface Feature {
  key: string;
  title: string[];
  body: string;
  shot: Shot;
}

const AURORA_SHOT: Shot = {
  name: 'aurora',
  pc: [1400, 572],
  sp: [780, 952],
  alt: 'Aurora のページ。つながっている 3 台の鯖（映像サークルの部室・まちの音楽室・ゲーム制作部）と、それぞれの鯖の動画が並んでいる',
};

const FEATURES: Feature[] = [
  {
    key: 'video',
    title: ['MP4 も WebM も、', 'そのまま投稿'],
    body: '画質ごとに変換して、見る人の回線に合わせて自動で切り替えます。画質は手動でも選べます。先にできた画質から公開されます。',
    shot: { name: 'video', pc: [1400, 788], sp: [780, 438], alt: '動画のプレイヤー。画質のメニューに「自動 (1080p)」と出ている' },
  },
  {
    key: 'music',
    title: ['聴きながら、', 'ほかの作品も見られる'],
    body: 'MP3・FLAC・WAV などの音声を、ジャケット画像と一緒に投稿できます。再生中の曲は画面の下に残り、ページを移っても止まりません。',
    shot: { name: 'musicbar', pc: [1400, 585], sp: [780, 728], alt: '作品一覧を見ているところ。画面の下に、再生中の曲「雨の日のピアノ」のバーが出ている' },
  },
];

/** そのほかの機能（一行ずつ）。 */
const MORE: [string, string][] = [
  ['ゲーム', 'Unity の WebGL を ZIP で上げると、ブラウザで遊べます。'],
  ['Web サイト', 'HTML・CSS・JS をまとめた ZIP を、そのままサイトとして公開できます。'],
  ['チーム', '仲間を招待して、メンバーだけに見せる投稿ができます。'],
  ['リンク限定', '一覧に出さず、リンクを渡した人だけに見せられます。'],
];

// 見出しの大きさはテーマの文字の大きさを使い、スマホでは 1 段小さくする
const heroTitleSx = (t: Theme) => ({
  fontWeight: 700,
  fontSize: { xs: t.typography.h4.fontSize, md: t.typography.h3.fontSize },
  lineHeight: 1.35,
});
const sectionTitleSx = (t: Theme) => ({
  fontWeight: 500,
  fontSize: { xs: t.typography.h5.fontSize, md: t.typography.h4.fontSize },
  lineHeight: 1.45,
});
const bodySx = { mt: 2, lineHeight: 1.9, maxWidth: 520 } as const;
// 節と節のあいだ（区切りは余白だけで付ける）
const sectionPy = { xs: 7, md: 10 } as const;

const LandingPage = () => {
  const { isAuthenticated } = useAuth();
  const exploreTo = isAuthenticated ? '/' : '/explore';
  const primary = isAuthenticated ? { to: '/upload', label: '作品を投稿する' } : { to: '/register', label: '無料で登録する' };
  const nowrap = { whiteSpace: 'nowrap' } as const;

  return (
    <Box sx={{ bgcolor: 'background.default', overflowX: 'hidden' }}>
      <Container maxWidth="lg">
        {/* ===== ファーストビュー：見出しと、実際の作品一覧 ===== */}
        <Box
          component="section"
          sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', md: '6fr 6fr' }, gap: { xs: 5, md: 6 }, alignItems: 'center', pt: { xs: 5, md: 10 }, pb: sectionPy }}
        >
          <Box>
            <Typography component="h1" sx={heroTitleSx}>
              <Phrases parts={['動画も', '音楽も', 'ゲームも、']} />
              <br />
              <Phrases parts={['自分たちの', '場所で。']} />
            </Typography>
            <Typography sx={{ ...bodySx, mt: 2.5, mb: 4 }}>
              Atmosidea は、だれでも自分のサーバーに立てられる作品投稿サイトです。見るだけならログインはいりません。
            </Typography>
            <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={{ px: 4, width: { xs: '100%', sm: 'auto' } }}>
              {primary.label}
            </Button>
            <Typography variant="body2" color="text.secondary" sx={{ mt: 2 }}>
              {isAuthenticated ? (
                <>
                  <Link component={RouterLink} to="/mypage" sx={nowrap}>マイページ</Link>
                  {'　'}
                  <Link component={RouterLink} to={exploreTo} sx={nowrap}>作品一覧</Link>
                </>
              ) : (
                <>
                  <Box component="span" sx={nowrap}>アカウントがあれば <Link component={RouterLink} to="/login">ログイン</Link></Box>
                  {'　'}
                  <Box component="span" sx={nowrap}>登録せずに <Link component={RouterLink} to={exploreTo}>作品を見てみる</Link></Box>
                </>
              )}
            </Typography>
          </Box>
          {/* PC では画面の右端へ少しはみ出させて、大きく見せる */}
          <Box sx={{ width: { md: 'calc(100% + 10vw)' } }}>
            <Screenshot
              eager
              shot={{ name: 'explore', pc: [1400, 692], sp: [780, 797], alt: 'Atmosidea の作品一覧。動画・ゲーム・Web サイト・音楽の作品が、サムネイル付きで並んでいる' }}
            />
          </Box>
        </Box>

        {/* ===== Aurora-Link（いちばん大きく） ===== */}
        <Box component="section" id="aurora" sx={{ py: sectionPy }}>
          <Typography component="h2" sx={sectionTitleSx}>
            <Phrases parts={['鯖どうしが、', 'つながる']} />
          </Typography>
          <Typography sx={{ ...bodySx, maxWidth: 640 }}>
            Atmosidea を立てたサーバー（鯖）どうしは、Aurora-Link でつながれます。つながった鯖で公開されている動画やゲーム、Web サイトも、ここから見られます。
          </Typography>
          <Link component={RouterLink} to="/aurora" sx={{ display: 'inline-block', mt: 2 }}>
            つながっている鯖の作品を見る
          </Link>
          <Box sx={{ mt: { xs: 4, md: 6 } }}>
            <Reveal>
              <Screenshot shot={AURORA_SHOT} />
            </Reveal>
          </Box>
        </Box>

        {/* ===== 動画・音楽：文と画面を左右に ===== */}
        {FEATURES.map((f, i) => {
          const flip = i % 2 === 1;
          return (
            <Box
              key={f.key}
              id={f.key}
              component="section"
              sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', md: flip ? '7fr 5fr' : '5fr 7fr' }, gap: { xs: 4, md: 8 }, alignItems: 'center', py: sectionPy }}
            >
              <Box sx={{ order: { md: flip ? 1 : 0 } }}>
                <Typography component="h2" sx={sectionTitleSx}>
                  <Phrases parts={f.title} />
                </Typography>
                <Typography sx={bodySx}>{f.body}</Typography>
              </Box>
              <Reveal>
                <Screenshot shot={f.shot} />
              </Reveal>
            </Box>
          );
        })}

        {/* ===== そのほか：一行ずつ ===== */}
        <Box component="section" sx={{ py: sectionPy }}>
          <Typography component="h2" sx={sectionTitleSx}>
            ほかに投稿・共有できるもの
          </Typography>
          <Box component="dl" sx={{ m: 0, mt: { xs: 3, md: 4 }, display: 'grid', gridTemplateColumns: { xs: '1fr', md: '1fr 1fr' }, columnGap: 8 }}>
            {MORE.map(([name, text]) => (
              <Box key={name} sx={{ display: 'grid', gridTemplateColumns: { xs: '1fr', sm: '7em 1fr' }, gap: { xs: 0.25, sm: 2 }, py: 2, borderTop: 1, borderColor: 'divider' }}>
                <Typography component="dt" sx={{ fontWeight: 700 }}>
                  {name}
                </Typography>
                <Typography component="dd" sx={{ m: 0 }}>
                  {text}
                </Typography>
              </Box>
            ))}
          </Box>
        </Box>

        {/* ===== 最後に ===== */}
        <Box component="section" sx={{ pt: sectionPy, pb: { xs: 10, md: 16 }, textAlign: 'center' }}>
          <Typography component="h2" sx={sectionTitleSx}>
            {isAuthenticated ? '次の作品を投稿する' : <Phrases parts={['アカウントを作って、', '投稿を始める']} />}
          </Typography>
          <Typography color="text.secondary" sx={{ mt: 1.5, mb: 4 }}>
            {isAuthenticated ? '動画・音楽・ゲーム・Web サイトを、同じ画面から投稿できます。' : '登録は無料で、Google アカウントでもできます。'}
          </Typography>
          <Button component={RouterLink} to={primary.to} variant="contained" size="large" sx={{ px: 4, width: { xs: '100%', sm: 'auto' } }}>
            {primary.label}
          </Button>
        </Box>
      </Container>
    </Box>
  );
};

export default LandingPage;
