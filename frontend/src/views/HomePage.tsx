import { useState, useEffect, useCallback } from 'react';
import axios from 'axios';
import { Container, Typography, Card, CardContent, CardMedia, Box, CircularProgress, Alert, Avatar, Tabs, Tab, useTheme, TextField } from '@mui/material';
import { Link, useLocation } from 'react-router-dom';
import { CARD_GRID_SX } from '../components/cardGrid';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import AuroraHomeSection from '../components/AuroraHomeSection';
import FeatureIntro from '../components/FeatureIntro';
import { useAuth } from '../context/AuthContext';

// 一覧に表示するコンテンツ 1 件（動画・ゲーム・静的サイト・音楽を共通の形にそろえたもの）。
interface Content {
  id: string;
  title: string;
  thumbnail_url?: string;
  // 投稿者 ID（動画・ゲーム・音楽）。型は number だが、API は UUID 文字列を返す
  uploader_id: number;
  // 投稿者 ID（静的サイトはこの名前で返る）
  user_id?: number;
  type: 'video' | 'game' | 'static-site' | 'music';
  uploader_name?: string;
  uploader_icon?: string;
  created_at: string;
  entry_point_path?: string;
  // アーティスト名（音楽だけ。無ければ空文字）
  artist?: string;
}



/**
 * トップページ。動画・ゲーム・静的サイト・音楽の一覧をまとめて取得し、
 * タブ（すべて / 種別ごと）とキーワード検索で表示する。
 * ログインしていない人には、一覧の上に Atmosidea でできることの紹介（FeatureIntro）を出す。
 */
const HomePage = () => {
  const [allNewContents, setAllNewContents] = useState<Content[]>([]);
  const [videos, setVideos] = useState<Content[]>([]);
  const [games, setGames] = useState<Content[]>([]);
  const [staticSites, setStaticSites] = useState<Content[]>([]);
  const [music, setMusic] = useState<Content[]>([]);
  // 初回読み込み中かどうか（検索による再取得中は isSearching を使う）
  const [loading, setLoading] = useState(true);
  const [isSearching, setIsSearching] = useState(false);
  const [error, setError] = useState('');
  const [tabIndex, setTabIndex] = useState(0);
  const [searchTerm, setSearchTerm] = useState('');
  // 入力が 500ms 止まった時点で確定する検索語（API 呼び出しに使う）
  const [debouncedSearchTerm, setDebouncedSearchTerm] = useState('');
  const theme = useTheme();
  const { isAuthenticated } = useAuth();
  const location = useLocation();
  // staticSiteDomainはHomePageでは直接使わないため削除

  // 検索語の入力をデバウンスし、入力のたびに API を呼ばないようにする。
  useEffect(() => {
    const handler = setTimeout(() => setDebouncedSearchTerm(searchTerm), 500);
    return () => clearTimeout(handler);
  }, [searchTerm]);

  // 確定した検索語が変わるたびに 4 種類の一覧を取得し、投稿者情報を付けて state に保存する。
  useEffect(() => {
    const fetchContents = async () => {
      try {
        setIsSearching(true);
        // 1. 4 種類の一覧を並行取得する（Cache-Control: no-store でキャッシュを使わないよう指定する）。
        // 音楽は新しく足したサービスなので、取得に失敗しても空として扱い、ほかの一覧は出す
        const query = debouncedSearchTerm ? `?q=${encodeURIComponent(debouncedSearchTerm)}` : '';

        const [videosRes, gamesRes, staticSitesRes, musicRes] = await Promise.all([
          axios.get(`/api/videos${query}`, { headers: { 'Cache-Control': 'no-store' } }),
          axios.get(`/api/games${query}`, { headers: { 'Cache-Control': 'no-store' } }),
          axios.get(`/api/static-sites${query}`, { headers: { 'Cache-Control': 'no-store' } }),
          axios.get(`/api/music${query}`, { headers: { 'Cache-Control': 'no-store' } }).catch((err) => {
            console.warn('Failed to fetch music:', err);
            return { data: [] };
          }),
        ]);

        // 2. 種別を付けて共通の形にそろえる（動画は thumbnail_path、音楽は cover_path をサムネ URL として使う）
        const videoData: Content[] = (videosRes.data || []).map((v: any) => ({ ...v, type: 'video', thumbnail_url: v.thumbnail_path }));
        const gameData: Content[] = (gamesRes.data || []).map((g: any) => ({ ...g, type: 'game' }));
        const staticSiteData: Content[] = (staticSitesRes.data || []).map((s: any) => ({ ...s, type: 'static-site' }));
        const musicData: Content[] = (musicRes.data || []).map((m: any) => ({ ...m, type: 'music', thumbnail_url: m.cover_path }));

        // 3. 全種別をまとめて新しい順に並べる
        const combinedContents = [...videoData, ...gameData, ...staticSiteData, ...musicData].sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime());
        
        // 4. 投稿者 ID（uploader_id または user_id）を重複なく集め、プロフィールを取得する
        const uploaderIds = [...new Set(combinedContents.map(c => c.uploader_id || c.user_id).filter(id => id != null && id !== 0))];

        if (uploaderIds.length > 0) {
          // プロフィールが無い投稿者がいても一覧全体を失敗させない（該当者は 'Unknown' 表示）
          const profiles = await Promise.all(uploaderIds.map(id =>
            axios.get(`/api/profile/${id}`)
              .then(res => ({ id, ...res.data }))
              .catch(() => ({ id }))
          ));
          const profileMap = new Map(profiles.map(p => [p.id, p]));

          // 投稿者名・アイコンと、サムネが無い場合の既定画像を付ける
          const enrich = (content: Content) => ({
            ...content,
            uploader_name: profileMap.get(content.uploader_id || content.user_id)?.username || 'Unknown',
            uploader_icon: profileMap.get(content.uploader_id || content.user_id)?.icon_url || '',
            thumbnail_url: content.thumbnail_url || (content.type === 'static-site' ? '/default-static-site.png' : '/placeholder.png'),
          });

          setAllNewContents(combinedContents.map(enrich));
          setVideos(videoData.map(enrich));
          setGames(gameData.map(enrich));
          setStaticSites(staticSiteData.map(enrich));
          setMusic(musicData.map(enrich));
        } else {
          // 投稿者 ID が 1 件も無い場合は付与処理をしない（既定サムネも付かない）
          setAllNewContents(combinedContents);
          setVideos(videoData);
          setGames(gameData);
          setStaticSites(staticSiteData);
          setMusic(musicData);
        }
      } catch (err) {
        console.error('Failed to fetch contents:', err);
        setError('コンテンツの読み込みに失敗しました。');
      } finally {
        setLoading(false);
        setIsSearching(false);
      }
    };

    fetchContents();
  }, [debouncedSearchTerm]);

  // タブ切り替えと検索欄入力のハンドラ。
  const handleTabChange = useCallback((_event: React.SyntheticEvent, newValue: number) => setTabIndex(newValue), []);
  const handleSearchChange = useCallback((e: React.ChangeEvent<HTMLInputElement>) => setSearchTerm(e.target.value), []);

  // サムネ URL にキャッシュバスタ（v=<URL 自身>）を付与する。
  // v の値は URL から決まるため、同じ URL なら同じ値になり、毎回の再取得にはならない。
  // （バックエンドは毎回ランダム名でサムネを差し替えるため、URL が変われば新しい画像が取得される）。
  const withCacheBuster = useCallback((url: string | undefined) => {
    if (!url) return url;
    const sep = url.includes('?') ? '&' : '?';
    return `${url}${sep}v=${encodeURIComponent(url)}`;
  }, []);

  // /#contents で来たら（紹介ページの「作品を見る」など）、読み込み後に一覧の見出しへスクロールする。
  useEffect(() => {
    if (loading || location.hash !== '#contents') return;
    document.getElementById('contents')?.scrollIntoView({ block: 'start' });
  }, [loading, location.hash]);

  // 未ログインの人に出す紹介（一覧の読み込み中も出す）
  const intro = isAuthenticated ? null : <FeatureIntro variant="home" />;

  // 初回読み込みが終わるまではスピナーのみ表示する（未ログインなら紹介は先に出す）。
  if (loading) return intro ? <Container maxWidth="lg"><Box sx={{ my: 4 }}>{intro}<CircularProgress /></Box></Container> : <CircularProgress />;

  // コンテンツのカードをグリッド表示する。カード全体が詳細ページへのリンクになる。
  const renderContentGrid = (contentArray: Content[]) => (
    <Box sx={CARD_GRID_SX}>
      {contentArray.map((content) => {
        const isStaticSite = content.type === 'static-site';
        // 静的サイトのカードも、サイト本体ではなく詳細ページ（StaticSiteDetailPage）へリンクする。
        // 音楽は /music/:id（複数形の s を付けない）
        const linkUrl = isStaticSite 
          ? `/static-sites/${content.id}`
          : content.type === 'music'
            ? `/music/${content.id}`
            : `/${content.type}s/${content.id}`;
        const CardComponent = Link; // Linkコンポーネントを直接使用

        return (
          <Box key={`${content.type}-${content.id}`}>
            <Card
              component={CardComponent}
              to={linkUrl}
              sx={{ height: '100%', display: 'flex', flexDirection: 'column', textDecoration: 'none', boxShadow: 1, position: 'relative', '&:hover': { transform: 'translateY(-4px)', boxShadow: 6 }, transition: 'transform 0.2s ease-in-out, box-shadow 0.2s ease-in-out' }}
            >
              <CardMedia image={withCacheBuster(content.thumbnail_url)} sx={{ aspectRatio: '16 / 9', backgroundSize: content.type === 'game' || content.type === 'music' ? 'contain' : 'cover', bgcolor: 'black' }} />
              <CardContent sx={{ flexGrow: 1 }}>
                <Typography gutterBottom variant="h6" component="div" noWrap>{content.title}</Typography>
                {/* 音楽はアーティスト名があれば曲名の下に出す */}
                {content.type === 'music' && content.artist && (
                  <Typography variant="body2" color="text.secondary" noWrap title={content.artist}>{content.artist}</Typography>
                )}
                <Box sx={{ display: 'flex', alignItems: 'center', mt: 1 }}>
                  <Avatar src={content.uploader_icon || '/default-icon.png'} sx={{ width: 24, height: 24, mr: 1, border: `1px solid ${theme.palette.background.paper}`, boxShadow: `0 0 0 1px ${theme.palette.grey[400]}` }} />
                  <Typography variant="body2" color="text.secondary">{content.uploader_name}</Typography>
                </Box>
              </CardContent>
              {/* 右上に種別アイコンを表示する */}
              <Box sx={{ position: 'absolute', top: 8, right: 8, backgroundColor: 'rgba(100, 100, 100, 0.7)', borderRadius: 1, p: '2px 4px', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
                {content.type === 'video' ? <VideocamIcon sx={{ fontSize: 18, color: 'white' }} /> : content.type === 'game' ? <SportsEsportsIcon sx={{ fontSize: 18, color: 'white' }} /> : content.type === 'music' ? <MusicNoteIcon sx={{ fontSize: 18, color: 'white' }} /> : <PublicIcon sx={{ fontSize: 18, color: 'white' }} />}
              </Box>
            </Card>
          </Box>
        );
      })}
    </Box>
  );

  return (
    <Container maxWidth="lg">
      <Box sx={{ my: { xs: 2, sm: 4 } }}>
        {intro}
        {/* id="contents" は紹介の「作品を見る」の飛び先。固定ヘッダーに隠れないよう上に余白を取る */}
        <Typography id="contents" variant="h4" component={intro ? 'h2' : 'h1'} gutterBottom sx={{ scrollMarginTop: 96 }}>コンテンツ一覧</Typography>
        <TextField label="検索" variant="outlined" fullWidth value={searchTerm} onChange={handleSearchChange} sx={{ mb: 3 }} />
        {isSearching && <Box sx={{ display: 'flex', justifyContent: 'center', my: 2 }}><CircularProgress size={24} /></Box>}
        <Box sx={{ borderBottom: 1, borderColor: 'divider', mb: 3 }}>
          <Tabs value={tabIndex} onChange={handleTabChange} aria-label="content category tabs" variant="scrollable" scrollButtons={false} sx={{ '& .MuiTab-root': { minWidth: { xs: 0, sm: 90 }, px: { xs: 1.5, sm: 2 } } }}>
            <Tab label="すべて" />
            <Tab label="動画" />
            <Tab label="ゲーム" />
            <Tab label="静的サイト" />
            <Tab label="音楽" />
          </Tabs>
        </Box>
        {/* エラー時はメッセージのみ、それ以外は選択中のタブの一覧を表示する */}
        {error ? <Alert severity="error">{error}</Alert> : (
          <>
            {tabIndex === 0 && renderContentGrid(allNewContents)}
            {tabIndex === 1 && renderContentGrid(videos)}
            {tabIndex === 2 && renderContentGrid(games)}
            {tabIndex === 3 && renderContentGrid(staticSites)}
            {tabIndex === 4 && renderContentGrid(music)}
          </>
        )}
        {/* Aurora-Link でつながっている鯖の動画・ゲーム・静的サイト（タブに合わせて出す。使われていなければ何も出ない。
            音楽は Aurora-Link で扱わないので、音楽のタブ（4）では何も出ない） */}
        <AuroraHomeSection query={debouncedSearchTerm} tab={tabIndex} />
      </Box>
    </Container>
  );
};

export default HomePage;