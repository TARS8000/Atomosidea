import type { ReactNode } from 'react';
import { Box, Typography } from '@mui/material';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import PauseIcon from '@mui/icons-material/Pause';
import SkipNextIcon from '@mui/icons-material/SkipNext';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import CheckIcon from '@mui/icons-material/Check';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import LockIcon from '@mui/icons-material/Lock';
import FullscreenIcon from '@mui/icons-material/Fullscreen';
import UploadFileIcon from '@mui/icons-material/UploadFile';

/**
 * ランディングページ（views/LandingPage.tsx）の「画面のイメージ」。
 * 実際の画面（HomePage・VideoDetailPage・MusicMiniPlayer・ShareLinkPanel など）の形を CSS だけで小さく描いた図で、
 * 画像ファイルや API は使わない（ログイン前でもすぐ出る・鯖ごとの中身に左右されない）。
 * 図は飾りなので、読み上げでは図ぜんたいを 1 つの説明（label）として読む。
 */

/** ブランドの色（theme.ts の primary・secondary）と、それをもとにした紹介ページ用の色。 */
export const BRAND = {
  indigo: '#556cd6',
  indigoLight: '#8b9cf0',
  teal: '#19857b',
  tealLight: '#3fc1b0',
  night: '#0e1330',
  ink: '#1c2140',
  aurora: 'linear-gradient(120deg, #556cd6 0%, #6f7fe6 35%, #19857b 100%)',
};

// 作品のサムネの代わりの色（実際の作品の画像は使わない）
const THUMBS = [
  'linear-gradient(135deg, #556cd6, #8b9cf0)',
  'linear-gradient(135deg, #19857b, #3fc1b0)',
  'linear-gradient(135deg, #f0a35e, #e0607e)',
  'linear-gradient(135deg, #2b3270, #556cd6)',
  'linear-gradient(135deg, #7c5cc4, #e0607e)',
  'linear-gradient(135deg, #3fc1b0, #c7e86b)',
];

/** 図の外枠（ブラウザの窓）。url を渡すとアドレス欄を出す。 */
export const MockFrame = ({ label, url, children, dark = false }: { label: string; url?: string; children: ReactNode; dark?: boolean }) => (
  <Box
    role="img"
    aria-label={label}
    sx={{
      borderRadius: 3,
      overflow: 'hidden',
      bgcolor: dark ? BRAND.ink : '#fff',
      // 濃い背景（ヒーロー）の中に置いても、白い窓の文字が白にならないよう色を決める
      color: dark ? '#fff' : BRAND.ink,
      boxShadow: '0 24px 60px -24px rgba(14, 19, 48, 0.45), 0 2px 6px rgba(14, 19, 48, 0.08)',
      border: '1px solid',
      borderColor: dark ? 'rgba(255,255,255,0.1)' : 'rgba(14,19,48,0.08)',
      userSelect: 'none',
    }}
  >
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.75, px: 1.5, py: 1, bgcolor: dark ? 'rgba(255,255,255,0.05)' : '#f1f3f8' }}>
      {['#ff6058', '#ffbd2e', '#28c941'].map((c) => (
        <Box key={c} sx={{ width: 9, height: 9, borderRadius: '50%', bgcolor: c, opacity: 0.85 }} />
      ))}
      {url && (
        <Box
          sx={{
            ml: 1, flex: 1, minWidth: 0, px: 1.25, py: 0.25, borderRadius: 5, fontSize: 11,
            color: dark ? 'rgba(255,255,255,0.6)' : 'text.secondary', bgcolor: dark ? 'rgba(255,255,255,0.08)' : '#fff',
            whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis',
          }}
        >
          {url}
        </Box>
      )}
    </Box>
    <Box aria-hidden>{children}</Box>
  </Box>
);

/** 文字の代わりの線（長さは % で） */
const Line = ({ w, h = 6, c = 'rgba(14,19,48,0.12)', mb = 0.75 }: { w: string; h?: number; c?: string; mb?: number }) => (
  <Box sx={{ width: w, height: h, borderRadius: h, bgcolor: c, mb }} />
);

const TYPE_ICONS = [VideocamIcon, SportsEsportsIcon, PublicIcon, MusicNoteIcon];

/** 作品のカード 1 枚（HomePage のカードの形）。 */
const MiniCard = ({ i, title }: { i: number; title?: string }) => {
  const Icon = TYPE_ICONS[i % TYPE_ICONS.length];
  return (
    <Box sx={{ borderRadius: 1.5, overflow: 'hidden', bgcolor: '#fff', boxShadow: '0 1px 3px rgba(14,19,48,0.15)' }}>
      <Box sx={{ position: 'relative', aspectRatio: '16 / 9', background: THUMBS[i % THUMBS.length] }}>
        <Box sx={{ position: 'absolute', top: 4, right: 4, display: 'flex', p: '1px 3px', borderRadius: 0.5, bgcolor: 'rgba(60,60,60,0.6)' }}>
          <Icon sx={{ fontSize: 11, color: '#fff' }} />
        </Box>
      </Box>
      <Box sx={{ p: 0.75 }}>
        {title ? (
          <Typography sx={{ fontSize: 10, fontWeight: 700, mb: 0.5, whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' }}>{title}</Typography>
        ) : (
          <Line w="80%" h={5} />
        )}
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.5 }}>
          <Box sx={{ width: 10, height: 10, borderRadius: '50%', bgcolor: THUMBS[(i + 2) % THUMBS.length].includes('#') ? '#c9cfe6' : '#ccc' }} />
          <Line w="40%" h={4} mb={0} />
        </Box>
      </Box>
    </Box>
  );
};

/** ヒーローの図：作品一覧と、下に流れる音楽のバー。 */
export const HeroMock = () => (
  <Box sx={{ position: 'relative' }}>
    <MockFrame label="作品一覧の画面のイメージ。動画・ゲーム・Web サイト・音楽のカードが並び、下に再生中の曲のバーがある" url="atmosidea / explore">
      <Box sx={{ p: { xs: 1.25, sm: 2 }, bgcolor: '#f4f6f8' }}>
        <Box sx={{ display: 'flex', gap: 0.75, mb: 1.25 }}>
          {['すべて', '動画', 'ゲーム', 'サイト', '音楽'].map((t, i) => (
            <Box key={t} sx={{ fontSize: 10, px: 1, py: 0.25, borderRadius: 5, fontWeight: 700, color: i === 0 ? '#fff' : 'text.secondary', bgcolor: i === 0 ? BRAND.indigo : 'rgba(14,19,48,0.06)' }}>
              {t}
            </Box>
          ))}
        </Box>
        <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(3, 1fr)', gap: { xs: 0.75, sm: 1.25 } }}>
          {['夜の街を歩く', 'ブロック迷路', 'ポートフォリオ', 'lo-fi #3', '海辺の朝', 'ドット RPG'].map((t, i) => (
            <MiniCard key={t} i={i} title={t} />
          ))}
        </Box>
      </Box>
    </MockFrame>
    {/* 音楽のミニプレイヤー（MusicMiniPlayer の形）。枠の下にはみ出させる */}
    <Box
      aria-hidden
      sx={{
        position: 'absolute', left: { xs: '6%', sm: '10%' }, right: { xs: '6%', sm: '10%' }, bottom: { xs: -22, sm: -26 },
        display: 'flex', alignItems: 'center', gap: 1, px: 1.25, py: 1, borderRadius: 2.5,
        bgcolor: 'rgba(255,255,255,0.96)', boxShadow: '0 14px 34px -12px rgba(14,19,48,0.5)',
      }}
    >
      <Box sx={{ width: 30, height: 30, borderRadius: 1, flexShrink: 0, background: THUMBS[4] }} />
      <Box sx={{ flex: 1, minWidth: 0 }}>
        <Typography sx={{ fontSize: 11, fontWeight: 700, lineHeight: 1.2 }} noWrap>lo-fi #3</Typography>
        <Box sx={{ mt: 0.5, height: 3, borderRadius: 3, bgcolor: 'rgba(14,19,48,0.1)' }}>
          <Box sx={{ width: '42%', height: '100%', borderRadius: 3, background: BRAND.aurora }} />
        </Box>
      </Box>
      <PauseIcon sx={{ fontSize: 20, color: BRAND.ink }} />
      <SkipNextIcon sx={{ fontSize: 20, color: 'text.secondary' }} />
    </Box>
  </Box>
);

/** 動画：プレイヤーと画質のメニュー。 */
export const VideoMock = () => (
  <MockFrame label="動画のプレイヤーの画面のイメージ。画質のメニューで自動・1080p・720p・360p を選べる" url="atmosidea / videos">
    <Box sx={{ p: { xs: 1.25, sm: 2 } }}>
      <Box sx={{ position: 'relative', aspectRatio: '16 / 9', borderRadius: 1.5, overflow: 'hidden', background: 'linear-gradient(160deg, #2b3270 0%, #0e1330 70%)' }}>
        {/* 山と月（動画の 1 場面のつもり） */}
        <Box sx={{ position: 'absolute', top: '18%', left: '18%', width: '9%', aspectRatio: '1', borderRadius: '50%', bgcolor: '#f6e7b4', boxShadow: '0 0 24px #f6e7b4' }} />
        <Box sx={{ position: 'absolute', bottom: 0, left: '-10%', width: '70%', height: '45%', bgcolor: '#1f6f78', clipPath: 'polygon(0 100%, 50% 0, 100% 100%)' }} />
        <Box sx={{ position: 'absolute', bottom: 0, right: '-15%', width: '80%', height: '60%', bgcolor: '#19857b', clipPath: 'polygon(0 100%, 55% 0, 100% 100%)', opacity: 0.85 }} />
        <Box sx={{ position: 'absolute', inset: 0, display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
          <Box sx={{ width: 44, height: 44, borderRadius: '50%', bgcolor: 'rgba(255,255,255,0.9)', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
            <PlayArrowIcon sx={{ color: BRAND.ink }} />
          </Box>
        </Box>
        {/* 画質のメニュー */}
        <Box sx={{ position: 'absolute', right: 8, bottom: 26, py: 0.5, borderRadius: 1, bgcolor: 'rgba(14,19,48,0.88)', minWidth: 88 }}>
          {['自動', '1080p', '720p', '360p'].map((q, i) => (
            <Box key={q} sx={{ display: 'flex', alignItems: 'center', gap: 0.5, px: 1, py: 0.2, fontSize: 10, color: '#fff' }}>
              <Box sx={{ width: 12, display: 'flex' }}>{i === 0 && <CheckIcon sx={{ fontSize: 11 }} />}</Box>
              {q}
              {i === 0 && <Box component="span" sx={{ opacity: 0.6, ml: 0.5 }}>(720p)</Box>}
            </Box>
          ))}
        </Box>
        <Box sx={{ position: 'absolute', left: 8, right: 8, bottom: 10, height: 3, borderRadius: 3, bgcolor: 'rgba(255,255,255,0.25)' }}>
          <Box sx={{ width: '35%', height: '100%', borderRadius: 3, bgcolor: BRAND.tealLight }} />
        </Box>
      </Box>
      <Box sx={{ mt: 1.5 }}>
        <Typography sx={{ fontSize: 13, fontWeight: 700, mb: 0.75 }}>夜の街を歩く</Typography>
        <Line w="70%" />
        <Line w="45%" mb={0} />
      </Box>
    </Box>
  </MockFrame>
);

/** 音楽：ジャケットと曲の一覧、下のバー。 */
export const MusicMock = () => (
  <MockFrame label="音楽のページのイメージ。ジャケット画像と曲名、再生のボタンがあり、下のバーで再生が続く" url="atmosidea / music" dark>
    <Box sx={{ p: { xs: 1.5, sm: 2.5 }, display: 'flex', gap: { xs: 1.5, sm: 2.5 }, alignItems: 'center' }}>
      <Box sx={{ width: { xs: 96, sm: 130 }, aspectRatio: '1', borderRadius: 2, flexShrink: 0, background: THUMBS[4], position: 'relative', overflow: 'hidden' }}>
        <Box sx={{ position: 'absolute', inset: '22%', borderRadius: '50%', border: '2px solid rgba(255,255,255,0.5)' }} />
        <Box sx={{ position: 'absolute', inset: '44%', borderRadius: '50%', bgcolor: 'rgba(255,255,255,0.7)' }} />
      </Box>
      <Box sx={{ flex: 1, minWidth: 0, color: '#fff' }}>
        <Typography sx={{ fontSize: 10, opacity: 0.6, letterSpacing: 1 }}>MUSIC</Typography>
        <Typography sx={{ fontSize: { xs: 15, sm: 18 }, fontWeight: 800, lineHeight: 1.3 }}>lo-fi #3</Typography>
        <Typography sx={{ fontSize: 11, opacity: 0.7, mb: 1.25 }}>night walker</Typography>
        <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: 0.5, px: 1.5, py: 0.5, borderRadius: 5, background: BRAND.aurora, fontSize: 11, fontWeight: 700 }}>
          <PlayArrowIcon sx={{ fontSize: 15 }} /> 再生
        </Box>
      </Box>
    </Box>
    <Box sx={{ mx: { xs: 1.5, sm: 2.5 }, mb: 1.5 }}>
      {['lo-fi #3', 'rain on the window', 'morning loop'].map((t, i) => (
        <Box key={t} sx={{ display: 'flex', alignItems: 'center', gap: 1, py: 0.6, borderTop: '1px solid rgba(255,255,255,0.08)', color: i === 0 ? BRAND.tealLight : 'rgba(255,255,255,0.75)', fontSize: 11 }}>
          <Box sx={{ width: 14, textAlign: 'right', opacity: 0.6 }}>{i + 1}</Box>
          <Box sx={{ flex: 1 }}>{t}</Box>
          {i === 0 && <MusicNoteIcon sx={{ fontSize: 13 }} />}
        </Box>
      ))}
    </Box>
    {/* 下のバー（ページを移っても止まらない） */}
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, px: 1.5, py: 1, bgcolor: 'rgba(255,255,255,0.06)', borderTop: '1px solid rgba(255,255,255,0.08)' }}>
      <Box sx={{ width: 22, height: 22, borderRadius: 0.75, background: THUMBS[4] }} />
      <Box sx={{ flex: 1, height: 3, borderRadius: 3, bgcolor: 'rgba(255,255,255,0.15)' }}>
        <Box sx={{ width: '58%', height: '100%', borderRadius: 3, background: BRAND.aurora }} />
      </Box>
      <PauseIcon sx={{ fontSize: 18, color: '#fff' }} />
    </Box>
  </MockFrame>
);

/** ゲーム：ZIP を上げると遊べる画面。 */
export const GameMock = () => (
  <MockFrame label="ゲームのページのイメージ。Unity WebGL のゲームがブラウザの中で動いている" url="atmosidea / games">
    <Box sx={{ p: { xs: 1.25, sm: 2 } }}>
      <Box sx={{ position: 'relative', aspectRatio: '16 / 10', borderRadius: 1.5, overflow: 'hidden', bgcolor: '#7ec8e3' }}>
        <svg viewBox="0 0 160 100" width="100%" height="100%" preserveAspectRatio="xMidYMid slice" style={{ display: 'block' }}>
          <rect x="0" y="78" width="160" height="22" fill="#5aa469" />
          <rect x="0" y="78" width="160" height="4" fill="#77c47f" />
          <rect x="26" y="58" width="20" height="8" fill="#c97b4a" />
          <rect x="60" y="46" width="28" height="8" fill="#c97b4a" />
          <rect x="104" y="36" width="20" height="8" fill="#c97b4a" />
          <rect x="68" y="38" width="6" height="6" fill="#f6d55c" />
          <rect x="110" y="28" width="6" height="6" fill="#f6d55c" />
          <rect x="34" y="66" width="10" height="12" fill={BRAND.indigo} />
          <rect x="36" y="69" width="2" height="2" fill="#fff" />
          <rect x="40" y="69" width="2" height="2" fill="#fff" />
          <circle cx="132" cy="18" r="8" fill="#fff6c7" />
          <rect x="128" y="70" width="10" height="8" fill="#e0607e" />
        </svg>
        <Box sx={{ position: 'absolute', top: 6, left: 8, fontSize: 10, fontWeight: 800, color: '#fff', textShadow: '0 1px 2px rgba(0,0,0,0.4)' }}>SCORE 0320</Box>
        <FullscreenIcon sx={{ position: 'absolute', right: 6, bottom: 6, fontSize: 18, color: '#fff' }} />
      </Box>
      <Box sx={{ mt: 1.25, display: 'flex', alignItems: 'center', gap: 1, p: 1, borderRadius: 1.5, border: '1px dashed', borderColor: 'rgba(85,108,214,0.5)', bgcolor: 'rgba(85,108,214,0.05)' }}>
        <UploadFileIcon sx={{ fontSize: 18, color: BRAND.indigo }} />
        <Typography sx={{ fontSize: 11, color: 'text.secondary' }}>WebGL-build.zip をアップロード</Typography>
        <Box sx={{ ml: 'auto', fontSize: 10, fontWeight: 700, color: BRAND.teal }}>100%</Box>
      </Box>
    </Box>
  </MockFrame>
);

/** Web サイト：ZIP の中身がそのままサイトになる。 */
export const SiteMock = () => (
  <MockFrame label="公開した Web サイトの画面のイメージ。HTML・CSS・JS がそのままサイトとして開く" url="https://my-portfolio.sites.example/">
    <Box sx={{ bgcolor: '#fffaf3' }}>
      <Box sx={{ display: 'flex', alignItems: 'center', px: 2, py: 1.25, borderBottom: '1px solid rgba(0,0,0,0.06)' }}>
        <Typography sx={{ fontSize: 12, fontWeight: 900, letterSpacing: 1 }}>MY WORKS</Typography>
        <Box sx={{ ml: 'auto', display: 'flex', gap: 1.5 }}>
          {[28, 22, 30].map((w) => <Box key={w} sx={{ width: w, height: 5, borderRadius: 3, bgcolor: 'rgba(0,0,0,0.2)' }} />)}
        </Box>
      </Box>
      <Box sx={{ px: 2, pt: 2.5, pb: 2 }}>
        <Typography sx={{ fontSize: { xs: 17, sm: 20 }, fontWeight: 900, lineHeight: 1.2, mb: 1 }}>
          Hello,<br />I make things.
        </Typography>
        <Line w="60%" c="rgba(0,0,0,0.12)" />
        <Line w="40%" c="rgba(0,0,0,0.12)" mb={1.75} />
        <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(3, 1fr)', gap: 1 }}>
          {[2, 0, 1].map((i) => <Box key={i} sx={{ aspectRatio: '4 / 3', borderRadius: 1, background: THUMBS[i] }} />)}
        </Box>
      </Box>
    </Box>
  </MockFrame>
);

/** メンバーの丸いアイコン */
const Avatar = ({ c, ch, size = 26 }: { c: string; ch: string; size?: number }) => (
  <Box sx={{ width: size, height: size, borderRadius: '50%', background: c, color: '#fff', fontSize: size * 0.42, fontWeight: 800, display: 'flex', alignItems: 'center', justifyContent: 'center', border: '2px solid #fff', flexShrink: 0 }}>
    {ch}
  </Box>
);

/** チーム：メンバーと、メンバーだけの投稿。 */
export const TeamMock = () => (
  <MockFrame label="チームのページのイメージ。メンバーの一覧と、メンバーだけに見える投稿、参加の申請を承認するボタンがある" url="atmosidea / teams">
    <Box sx={{ p: { xs: 1.5, sm: 2 } }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, mb: 1.5 }}>
        <Box sx={{ width: 34, height: 34, borderRadius: 1.5, background: BRAND.aurora }} />
        <Box sx={{ flex: 1, minWidth: 0 }}>
          <Typography sx={{ fontSize: 13, fontWeight: 800 }}>ゲーム制作部</Typography>
          <Typography sx={{ fontSize: 10, color: 'text.secondary' }}>メンバー 5 人・非公開</Typography>
        </Box>
        <Box sx={{ display: 'flex' }}>
          {[['#556cd6', 'A'], ['#19857b', 'K'], ['#e0607e', 'M'], ['#f0a35e', 'S']].map(([c, ch], i) => (
            <Box key={ch} sx={{ ml: i ? -0.75 : 0 }}><Avatar c={c} ch={ch} size={24} /></Box>
          ))}
        </Box>
      </Box>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(2, 1fr)', gap: 1, mb: 1.5 }}>
        {[1, 3].map((i) => (
          <Box key={i} sx={{ position: 'relative' }}>
            <MiniCard i={i} />
            <Box sx={{ position: 'absolute', top: 4, left: 4, display: 'flex', alignItems: 'center', gap: 0.25, px: 0.5, borderRadius: 0.5, bgcolor: 'rgba(14,19,48,0.75)', color: '#fff', fontSize: 9 }}>
              <LockIcon sx={{ fontSize: 10 }} /> メンバーだけ
            </Box>
          </Box>
        ))}
      </Box>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, p: 1, borderRadius: 1.5, bgcolor: '#f4f6f8' }}>
        <Avatar c="#7c5cc4" ch="R" size={24} />
        <Typography sx={{ fontSize: 11, flex: 1 }}>R さんが参加を申請しています</Typography>
        <Box sx={{ fontSize: 10, fontWeight: 700, color: '#fff', bgcolor: BRAND.teal, px: 1, py: 0.25, borderRadius: 1 }}>承認</Box>
      </Box>
    </Box>
  </MockFrame>
);

/** マイページ：背景・アイコン・自己紹介と自分の作品。 */
export const ProfileMock = () => (
  <MockFrame label="マイページのイメージ。背景画像・アイコン・自己紹介と、自分の作品の一覧がある" url="atmosidea / mypage">
    <Box sx={{ height: { xs: 64, sm: 80 }, background: 'linear-gradient(120deg, #f0a35e, #e0607e 50%, #7c5cc4)' }} />
    <Box sx={{ px: 2, pb: 2 }}>
      <Box sx={{ display: 'flex', alignItems: 'flex-end', gap: 1.25, mt: -3.5, mb: 1.25 }}>
        <Avatar c={BRAND.aurora} ch="あ" size={60} />
        <Box sx={{ pb: 0.5, minWidth: 0 }}>
          <Typography sx={{ fontSize: 14, fontWeight: 800 }}>あおい</Typography>
          <Typography sx={{ fontSize: 10, color: 'text.secondary' }}>映像と音楽をつくっています</Typography>
        </Box>
        <Box sx={{ ml: 'auto', mb: 0.5, fontSize: 10, fontWeight: 700, color: BRAND.indigo, border: '1px solid', borderColor: BRAND.indigo, borderRadius: 1, px: 1, py: 0.25, whiteSpace: 'nowrap' }}>
          編集
        </Box>
      </Box>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(3, 1fr)', gap: 1 }}>
        {[0, 4, 5].map((i) => <MiniCard key={i} i={i} />)}
      </Box>
    </Box>
  </MockFrame>
);

/** リンク限定共有：ShareLinkPanel の形。 */
export const ShareMock = () => (
  <MockFrame label="リンク限定の設定のイメージ。スイッチを入れると共有リンクができ、コピーや作り直しができる">
    <Box sx={{ p: { xs: 1.5, sm: 2.5 } }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, mb: 1.5 }}>
        <LockIcon sx={{ fontSize: 18, color: BRAND.indigo }} />
        <Typography sx={{ fontSize: 13, fontWeight: 800, flex: 1 }}>プライベートリンク</Typography>
        {/* スイッチ（ON） */}
        <Box sx={{ width: 34, height: 18, borderRadius: 9, bgcolor: BRAND.indigo, position: 'relative' }}>
          <Box sx={{ position: 'absolute', right: 2, top: 2, width: 14, height: 14, borderRadius: '50%', bgcolor: '#fff' }} />
        </Box>
      </Box>
      <Typography sx={{ fontSize: 11, color: 'text.secondary', mb: 1.25 }}>一覧や検索には出ません。リンクを知っている人だけが見られます。</Typography>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, p: 1, borderRadius: 1.5, border: '1px solid rgba(14,19,48,0.15)', mb: 1.25 }}>
        <Typography sx={{ fontSize: 11, flex: 1, minWidth: 0, fontFamily: 'monospace', whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' }}>
          …/videos/8f3c…?share=k2Qx9…
        </Typography>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.5, fontSize: 10, fontWeight: 700, color: '#fff', bgcolor: BRAND.indigo, px: 1, py: 0.4, borderRadius: 1, flexShrink: 0 }}>
          <ContentCopyIcon sx={{ fontSize: 12 }} /> コピー
        </Box>
      </Box>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.75, fontSize: 11, color: BRAND.teal, fontWeight: 700 }}>
        <CheckIcon sx={{ fontSize: 14 }} /> コピーしました
      </Box>
    </Box>
  </MockFrame>
);

/** Aurora-Link：鯖どうしがつながる図（SVG）。 */
export const AuroraMock = () => {
  // 真ん中が「この鯖」。まわりの鯖と線でつながる
  const nodes = [
    { x: 50, y: 18, label: 'tokyo' },
    { x: 86, y: 40, label: 'studio' },
    { x: 76, y: 82, label: 'club' },
    { x: 22, y: 80, label: 'lab' },
    { x: 13, y: 38, label: 'home' },
  ];
  return (
    <MockFrame label="Aurora-Link の図。真ん中のこの鯖と、まわりのほかの Atmosidea の鯖が線でつながっている" dark>
      <Box sx={{ position: 'relative', aspectRatio: { xs: '4 / 3', sm: '16 / 11' }, background: `radial-gradient(ellipse at 50% 120%, rgba(63,193,176,0.35), transparent 60%), radial-gradient(ellipse at 20% -10%, rgba(85,108,214,0.45), transparent 55%), ${BRAND.night}` }}>
        <svg viewBox="0 0 100 100" preserveAspectRatio="none" width="100%" height="100%" style={{ position: 'absolute', inset: 0 }}>
          <defs>
            <linearGradient id="landing-aurora-line" x1="0" x2="1">
              <stop offset="0" stopColor={BRAND.indigoLight} />
              <stop offset="1" stopColor={BRAND.tealLight} />
            </linearGradient>
          </defs>
          {nodes.map((n) => (
            <line key={n.label} x1="50" y1="52" x2={n.x} y2={n.y} stroke="url(#landing-aurora-line)" strokeWidth="0.6" strokeDasharray="2 1.5" vectorEffect="non-scaling-stroke" />
          ))}
          <line x1={nodes[0].x} y1={nodes[0].y} x2={nodes[1].x} y2={nodes[1].y} stroke="rgba(255,255,255,0.18)" strokeWidth="0.5" vectorEffect="non-scaling-stroke" />
          <line x1={nodes[3].x} y1={nodes[3].y} x2={nodes[4].x} y2={nodes[4].y} stroke="rgba(255,255,255,0.18)" strokeWidth="0.5" vectorEffect="non-scaling-stroke" />
        </svg>
        {nodes.map((n, i) => (
          <Box key={n.label} sx={{ position: 'absolute', left: `${n.x}%`, top: `${n.y}%`, transform: 'translate(-50%, -50%)', textAlign: 'center' }}>
            <Box sx={{ width: { xs: 26, sm: 32 }, height: { xs: 26, sm: 32 }, mx: 'auto', borderRadius: 1.5, bgcolor: 'rgba(255,255,255,0.1)', border: '1px solid rgba(255,255,255,0.25)', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
              <Box sx={{ width: 10, height: 10, borderRadius: '50%', bgcolor: i % 2 ? BRAND.tealLight : BRAND.indigoLight, boxShadow: `0 0 10px ${i % 2 ? BRAND.tealLight : BRAND.indigoLight}` }} />
            </Box>
            <Typography sx={{ fontSize: 9, color: 'rgba(255,255,255,0.7)', mt: 0.25 }}>{n.label}</Typography>
          </Box>
        ))}
        {/* 真ん中：この鯖 */}
        <Box sx={{ position: 'absolute', left: '50%', top: '52%', transform: 'translate(-50%, -50%)', textAlign: 'center' }}>
          <Box sx={{ px: 1.5, py: 0.75, borderRadius: 2, background: BRAND.aurora, color: '#fff', fontSize: { xs: 11, sm: 12 }, fontWeight: 800, boxShadow: '0 0 30px rgba(111,127,230,0.6)', whiteSpace: 'nowrap' }}>
            この鯖
          </Box>
        </Box>
      </Box>
      <Box sx={{ display: 'flex', gap: 1, p: 1.25, overflow: 'hidden' }}>
        {[0, 1, 2].map((i) => (
          <Box key={i} sx={{ flex: 1, minWidth: 0, display: 'flex', alignItems: 'center', gap: 0.75, p: 0.75, borderRadius: 1, bgcolor: 'rgba(255,255,255,0.06)' }}>
            <Box sx={{ width: 24, height: 16, borderRadius: 0.5, flexShrink: 0, background: THUMBS[i + 1] }} />
            <Typography noWrap sx={{ fontSize: 9, color: 'rgba(255,255,255,0.75)' }}>{['studio', 'club', 'lab'][i]} の作品</Typography>
          </Box>
        ))}
      </Box>
    </MockFrame>
  );
};
