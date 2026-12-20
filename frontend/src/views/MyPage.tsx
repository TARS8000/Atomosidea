import { useState, useEffect, useRef } from 'react';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import { Container, Typography, Box, Tab, Tabs, Card, CardActionArea, CardContent, CardMedia, Grid, CircularProgress, Alert, CardActions, IconButton, Avatar, Paper, Button as MuiButton, Dialog, DialogContent, DialogTitle, DialogActions, useTheme } from '@mui/material';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { CARD_GRID_SX } from '../components/cardGrid';
import EditIcon from '@mui/icons-material/Edit';
import DeleteIcon from '@mui/icons-material/Delete';
import TuneIcon from '@mui/icons-material/Tune';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import CopyIcon from '@mui/icons-material/ContentCopy';
import LinkIcon from '@mui/icons-material/Link';
import GroupIcon from '@mui/icons-material/Group';
import { teamApi, Team } from '../api/team';
import { useAuroraInstalled } from '../api/auroraShare';
import AuroraShareList from '../components/AuroraShareList';

// 「ほかの鯖に見せる」タブの番号（Aurora-Link が動いている鯖でだけ出す）
const AURORA_SHARE_TAB = 5;

// マイページに表示するコンテンツ 1 件（/api/my/* の結果に種別を付けたもの）。
interface Content {
  id: string;
  title: string;
  thumbnail_url?: string;
  type: 'video' | 'game' | 'static-site' | 'music';
  uploader_id?: number;
  uploader_name?: string;
  uploader_icon?: string;
  created_at: string;
  description?: string;
  status?: string;
  entry_point_path?: string;
  // アーティスト名（音楽だけ）
  artist?: string;
  /** リンク限定（共有リンクを知っている人だけが見られる）か。共有リンクは詳細ページで扱う */
  is_private?: boolean;
}

// /api/profile/:id から取得するプロフィール。
interface Profile {
  username: string;
  bio: string;
  icon_url: string;
  background_image_url: string;
}



/**
 * マイページ。自分のプロフィールと投稿したコンテンツを表示し、編集・調整・削除の操作を提供する。
 */
const MyPage = () => {
  const { token, user, isLoading: isAuthLoading } = useAuth();
  const navigate = useNavigate();
  const theme = useTheme();
  const [profile, setProfile] = useState<Profile | null>(null);
  const [allMyContents, setAllMyContents] = useState<Content[]>([]);
  const [videos, setVideos] = useState<Content[]>([]);
  const [games, setGames] = useState<Content[]>([]);
  const [staticSites, setStaticSites] = useState<Content[]>([]);
  const [music, setMusic] = useState<Content[]>([]);
  const [error, setError] = useState('');
  // 所属チームのうち公開チームだけ（非公開チームはプロフィールに出さない）
  const [publicTeams, setPublicTeams] = useState<Team[]>([]);
  const [searchParams] = useSearchParams();
  // ?tab=aurora-share で「ほかの鯖に見せる」のタブを開く
  const [tabIndex, setTabIndex] = useState(() => (searchParams.get('tab') === 'aurora-share' ? AURORA_SHARE_TAB : 0));
  // この鯖で Aurora-Link が動いているか（動いていなければ「ほかの鯖に見せる」のタブを出さない）
  const auroraInstalled = useAuroraInstalled();
  // 「ほかの鯖」タブは Aurora-Link の確かめのあとに出る。スマホではタブの列が横に送られるので、
  // 出たあと（と選び直したとき）に、選んだタブが列の中で見える位置まで送る
  const tabsRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!auroraInstalled) return;
    const reveal = () => {
      const root = tabsRef.current;
      const scroller = root?.querySelector<HTMLElement>('.MuiTabs-scroller');
      const selected = root?.querySelector<HTMLElement>('.Mui-selected');
      if (!scroller || !selected) return;
      const left = selected.offsetLeft;
      const right = left + selected.offsetWidth;
      if (left < scroller.scrollLeft) {
        scroller.scrollLeft = left;
      } else if (right > scroller.scrollLeft + scroller.clientWidth) {
        scroller.scrollLeft = right - scroller.clientWidth;
      }
    };
    // MUI の Tabs 自身の送りと重ならないよう、少し待ってから（念のため 2 回）
    const timers = [300, 900].map((ms) => window.setTimeout(reveal, ms));
    return () => timers.forEach((t) => window.clearTimeout(t));
  }, [auroraInstalled, tabIndex]);
  useEffect(() => {
    if (auroraInstalled === false) setTabIndex((t) => (t === AURORA_SHARE_TAB ? 0 : t));
  }, [auroraInstalled]);
  const [isBioDialogOpen, setIsBioDialogOpen] = useState(false);
  // 自己紹介が 3 行分の表示枠からはみ出しているか（「さらに表示」ボタンの表示判定）
  const [isBioOverflowing, setIsBioOverflowing] = useState(false);
  const bioRef = useRef<HTMLParagraphElement>(null);
  // UserID をコピーした直後かどうか（ボタンのツールチップ切り替え用）
  const [copiedId, setCopiedId] = useState(false);
  // 静的サイトを配信するドメイン（ビルド時の環境変数。未設定なら localhost）
  const staticSiteDomain = process.env.NEXT_PUBLIC_STATIC_SITE_DOMAIN || 'localhost';

  // 認証情報の読み込み完了後に、プロフィールと自分のコンテンツ一覧を並行取得する。
  useEffect(() => {
    const fetchData = async () => {
      if (!token || !user || user.userID === undefined) return;
      try {
        // 音楽は新しく足した一覧なので、取得に失敗しても空として扱い、ページ全体はエラーにしない
        const [profileRes, videosRes, gamesRes, staticSitesRes, musicRes] = await Promise.all([
          axios.get(`/api/profile/${user.userID}`),
          axios.get('/api/my/videos', { headers: { Authorization: `Bearer ${token}` } }),
          axios.get('/api/my/games', { headers: { Authorization: `Bearer ${token}` } }),
          axios.get('/api/my/static-sites', { headers: { Authorization: `Bearer ${token}` } }),
          axios.get('/api/my/music', { headers: { Authorization: `Bearer ${token}` } }).catch((err) => {
            console.warn('Failed to fetch my music:', err);
            return { data: [] };
          }),
        ]);
        setProfile(profileRes.data);
        
        // 種別を付け、全種別をまとめて新しい順に並べる
        const videoData: Content[] = (videosRes.data || []).map((v: any) => ({ ...v, type: 'video' }));
        const gameData: Content[] = (gamesRes.data || []).map((g: any) => ({ ...g, type: 'game' }));
        const staticSiteData: Content[] = (staticSitesRes.data || []).map((s: any) => ({ ...s, type: 'static-site' }));
        // 音楽の thumbnail_url はジャケット画像（cover_path）
        const musicData: Content[] = (musicRes.data || []).map((m: any) => ({ ...m, type: 'music' }));

        const combinedContents = [...videoData, ...gameData, ...staticSiteData, ...musicData].sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime());
        
        // 投稿者名・アイコン（自分のプロフィール）と、サムネが無い場合の既定画像を付ける
        const enrich = (content: Content) => ({
          ...content,
          uploader_name: profileRes.data.username || 'Unknown',
          uploader_icon: profileRes.data.icon_url || '',
          thumbnail_url: content.thumbnail_url || (content.type === 'static-site' ? '/default-static-site.png' : '/placeholder.png'),
        });

        setAllMyContents(combinedContents.map(enrich));
        setVideos(videoData.map(enrich));
        setGames(gameData.map(enrich));
        setStaticSites(staticSiteData.map(enrich));
        setMusic(musicData.map(enrich));
      } catch (err) {
        setError('コンテンツの読み込みに失敗しました。');
        console.error(err);
      }
    };

    if (!isAuthLoading && user) fetchData();
  }, [isAuthLoading, user, token]);

  // 所属チームを取得し、公開チームだけを残す。
  // 取得に失敗してもページ全体はエラーにせず、チーム欄を出さないだけにする。
  useEffect(() => {
    if (isAuthLoading || !token || !user) return;
    let cancelled = false;
    teamApi.listMine()
      .then((res) => {
        if (!cancelled) setPublicTeams((res.data || []).filter((t) => t.is_public));
      })
      .catch((err) => console.error('Failed to load teams', err));
    return () => { cancelled = true; };
  }, [isAuthLoading, user, token]);

  // プロフィール表示後に、自己紹介が表示枠からはみ出しているかを判定する。
  useEffect(() => {
    if (bioRef.current) {
      setIsBioOverflowing(bioRef.current.scrollHeight > bioRef.current.clientHeight);
    }
  }, [profile]);

  // タブ切り替えのハンドラ。
  const handleTabChange = (_: React.SyntheticEvent, newValue: number) => setTabIndex(newValue);

  // UserID をクリップボードにコピーし、1.5 秒間「コピーしました」を表示する。
  // Clipboard API が使えない場合（非 HTTPS など）は textarea と execCommand で代替する。
  const handleCopyUserId = async () => {
    if (!user) return;
    try {
      await navigator.clipboard.writeText(user.userID);
    } catch {
      const textArea = document.createElement('textarea');
      textArea.value = user.userID;
      document.body.appendChild(textArea);
      textArea.select();
      document.execCommand('copy');
      document.body.removeChild(textArea);
    }
    setCopiedId(true);
    setTimeout(() => setCopiedId(false), 1500);
  };

  // 確認後にコンテンツを削除し、成功したら各一覧から取り除く。
  // 失敗すると error が設定され、ページ全体がエラー表示に切り替わる。
  const handleDelete = async (type: Content['type'], id: string) => {
    const typeLabel = { video: '動画', game: 'ゲーム', 'static-site': '静的サイト', music: '音楽' }[type];
    if (window.confirm(`本当にこの${typeLabel}を削除しますか？`)) {
      try {
        // 種別ごとの削除 API（動画だけパスの形が異なる）
        const urlMap: Record<Content['type'], string> = {
          video: `/api/videos/delete/${id}`,
          game: `/api/games/${id}`,
          'static-site': `/api/static-sites/${id}`,
          music: `/api/music/${id}`,
        };
        await axios.delete(urlMap[type], { headers: { Authorization: `Bearer ${token}` } });
        
        setAllMyContents(prev => prev.filter(c => !(c.id === id && c.type === type)));
        if (type === 'video') setVideos(prev => prev.filter(v => v.id !== id));
        if (type === 'game') setGames(prev => prev.filter(g => g.id !== id));
        if (type === 'static-site') setStaticSites(prev => prev.filter(s => s.id !== id));
        if (type === 'music') setMusic(prev => prev.filter(m => m.id !== id));
      } catch (err) {
        console.error(`Failed to delete ${type}`, err);
        setError(`削除に失敗しました。`);
      }
    }
  };

  // 認証読み込み中・未ログイン・エラー時は、一覧の代わりに状態を表示する。
  if (isAuthLoading) return <CircularProgress />;
  if (!user) return <Alert severity="error">このページを表示するにはログインが必要です。</Alert>;
  if (error) return <Alert severity="error">{error}</Alert>;

  // コンテンツのカードを並べる。静的サイトは公開 URL を新しいタブで開き、それ以外は詳細ページへ遷移する（音楽は /music/:id）。
  const renderContentCards = (contentArray: Content[]) => (
    <Box sx={CARD_GRID_SX}>
      {contentArray.map((content) => {
        const isStaticSite = content.type === 'static-site';
        // 静的サイトは http://<サイトID>.<ドメイン>:3001/<エントリーポイント> で開く。
        // /api/my/static-sites は entry_point_path を返さないため、実際には常に index.html になる。
        const linkUrl = isStaticSite 
          ? `http://${content.id}.${staticSiteDomain}:3001/${content.entry_point_path || 'index.html'}`
          : content.type === 'music'
            ? `/music/${content.id}`
            : `/${content.type}s/${content.id}`;
        const CardComponent = isStaticSite ? 'a' : Link;

        return (
          <Box key={`${content.type}-${content.id}`}>
            <Card
              component={CardComponent}
              href={isStaticSite ? linkUrl : undefined}
              to={!isStaticSite ? linkUrl : undefined}
              target={isStaticSite ? '_blank' : undefined}
              rel={isStaticSite ? 'noopener noreferrer' : undefined}
              sx={{ 
                height: '100%',
                display: 'flex', 
                flexDirection: 'column', 
                textDecoration: 'none',
                boxShadow: 1,
                position: 'relative',
                '&:hover': { transform: 'translateY(-4px)', boxShadow: 6 },
                transition: 'transform 0.2s ease-in-out, box-shadow 0.2s ease-in-out',
              }}
            >
              <CardMedia 
                image={content.thumbnail_url}
                sx={{ aspectRatio: '16 / 9', backgroundSize: content.type === 'game' || content.type === 'music' ? 'contain' : 'cover', bgcolor: 'black' }} 
              />
              <CardContent sx={{ flexGrow: 1 }}>
                <Typography gutterBottom variant="h6" component="div" noWrap>{content.title}</Typography>
                <Box sx={{ display: 'flex', alignItems: 'center', mt: 1 }}>
                  <Avatar src={content.uploader_icon || '/default-icon.png'} sx={{ width: 24, height: 24, mr: 1, border: `1px solid ${theme.palette.background.paper}`, bgcolor: theme.palette.grey[400], boxShadow: `0 0 0 1px ${theme.palette.grey[400]}` }} />
                  <Typography variant="body2" color="text.secondary">{content.uploader_name}</Typography>
                </Box>
              </CardContent>
              {content.is_private && (
                <Box title="リンク限定" sx={{ position: 'absolute', top: 8, left: 8, backgroundColor: 'rgba(100, 100, 100, 0.7)', borderRadius: 1, p: '2px 6px', display: 'flex', alignItems: 'center', gap: 0.5, color: 'white' }}>
                  <LinkIcon sx={{ fontSize: 16 }} />
                  <Typography variant="caption" sx={{ color: 'white' }}>リンク限定</Typography>
                </Box>
              )}
              <Box sx={{ position: 'absolute', top: 8, right: 8, backgroundColor: 'rgba(100, 100, 100, 0.7)', borderRadius: 1, p: '2px 4px', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
                {content.type === 'video' ? <VideocamIcon sx={{ fontSize: 18, color: 'white' }} /> : content.type === 'game' ? <SportsEsportsIcon sx={{ fontSize: 18, color: 'white' }} /> : content.type === 'music' ? <MusicNoteIcon sx={{ fontSize: 18, color: 'white' }} /> : <PublicIcon sx={{ fontSize: 18, color: 'white' }} />}
              </Box>
              {/* 操作ボタン。カード全体がリンクのため、preventDefault でカードの遷移を止めてから処理する */}
              <CardActions sx={{ justifyContent: 'flex-end' }}>
                {content.type === 'video' && (
                  <>
                    <IconButton onClick={(e) => { e.preventDefault(); navigate(`/edit-video/${content.id}`); }} aria-label="編集"><EditIcon /></IconButton>
                    <IconButton onClick={(e) => { e.preventDefault(); handleDelete('video', content.id); }} aria-label="削除"><DeleteIcon /></IconButton>
                  </>
                )}
                {content.type === 'game' && (
                  <>
                    <IconButton onClick={(e) => { e.preventDefault(); navigate(`/adjust-game/${content.id}`); }} aria-label="調整"><TuneIcon /></IconButton>
                    <IconButton onClick={(e) => { e.preventDefault(); navigate(`/edit-game/${content.id}`); }} aria-label="編集"><EditIcon /></IconButton>
                    <IconButton onClick={(e) => { e.preventDefault(); handleDelete('game', content.id); }} aria-label="削除"><DeleteIcon /></IconButton>
                  </>
                )}
                {content.type === 'static-site' && (
                  <>
                    <IconButton onClick={(e) => { e.preventDefault(); navigate(`/static-sites/${content.id}`); }} aria-label="詳細"><OpenInNewIcon /></IconButton>
                    <IconButton onClick={(e) => { e.preventDefault(); handleDelete('static-site', content.id); }} aria-label="削除"><DeleteIcon /></IconButton>
                  </>
                )}
                {content.type === 'music' && (
                  <>
                    <IconButton onClick={(e) => { e.preventDefault(); navigate(`/edit-music/${content.id}`); }} aria-label="編集"><EditIcon /></IconButton>
                    <IconButton onClick={(e) => { e.preventDefault(); handleDelete('music', content.id); }} aria-label="削除"><DeleteIcon /></IconButton>
                  </>
                )}
              </CardActions>
            </Card>
          </Box>
        );
      })}
    </Box>
  );

  return (
    <Container>
      {/* プロフィール（背景画像・アイコン・名前・自己紹介・UserID） */}
      {profile && (
        <Paper sx={{ mb: 4, boxShadow: 3, borderRadius: 3, overflow: 'hidden' }}>
          <Box sx={{ height: { xs: 120, sm: 160 }, width: '100%', backgroundSize: 'cover', backgroundPosition: 'center', backgroundImage: `url(${profile.background_image_url || '/default-background.jpg'})`, backgroundColor: 'grey.300', borderBottom: `2px solid ${theme.palette.grey[400]}` }} />
          <Box sx={{ px: { xs: 2, sm: 3 }, pb: 3, pt: { xs: 6, sm: 7 }, bgcolor: 'background.paper', position: 'relative' }}>
            <Avatar src={profile.icon_url || '/default-icon.png'} sx={{ width: { xs: 80, sm: 100 }, height: { xs: 80, sm: 100 }, position: 'absolute', top: { xs: -40, sm: -50 }, left: { xs: 16, sm: 24 }, border: `4px solid ${theme.palette.background.paper}`, bgcolor: theme.palette.grey[400], boxShadow: `0 0 0 2px ${theme.palette.grey[400]}` }} />
            <Typography variant="h4" component="h1" fontWeight="bold" sx={{ wordBreak: 'break-word' }}>{profile.username}</Typography>
{/* 自己紹介は 3 行まで表示し、はみ出す場合は「さらに表示」で全文のダイアログを開く */}
{profile.bio && (
               <Box sx={{ mt: 2 }}>
                 <Typography ref={bioRef} variant="h6" color="text.secondary" sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word', lineHeight: '1.5em', maxHeight: '4.5em', overflow: 'hidden' }}>{profile.bio}</Typography>
                 {isBioOverflowing && <Box sx={{ display: 'flex', justifyContent: 'flex-end' }}><MuiButton onClick={() => setIsBioDialogOpen(true)} size="small" sx={{ mt: 0.5, textTransform: 'none', padding: 0, fontWeight: 'bold' }}>さらに表示</MuiButton></Box>}
               </Box>
             )}
             {/* UserID の表示とコピーボタン */}
             <Box sx={{ mt: 2, display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 1 }}>
               <Box sx={{ minWidth: 0 }}>
                 <Typography variant="caption" color="text.secondary" display="block">UserID</Typography>
                 <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>{user.userID}</Typography>
               </Box>
               <IconButton size="small" onClick={handleCopyUserId} title={copiedId ? 'コピーしました' : 'UserIDをコピー'}>
                 <CopyIcon fontSize="small" />
               </IconButton>
             </Box>
           </Box>
        </Paper>
      )}
      {/* 自己紹介の全文を表示するダイアログ */}
      <Dialog open={isBioDialogOpen} onClose={() => setIsBioDialogOpen(false)} maxWidth="md" fullWidth>
        <DialogTitle>{profile?.username}の自己紹介</DialogTitle>
        <DialogContent><Typography sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{profile?.bio}</Typography></DialogContent>
        <DialogActions><MuiButton onClick={() => setIsBioDialogOpen(false)}>閉じる</MuiButton></DialogActions>
      </Dialog>
      {/* 所属チーム（公開チームのみ）。0 件なら欄ごと出さない */}
      {publicTeams.length > 0 && (
        <Box sx={{ mb: 4 }}>
          <Typography variant="h5" component="h2" gutterBottom>所属チーム</Typography>
          <Grid container spacing={2}>
            {publicTeams.map((team) => (
              <Grid item xs={12} sm={6} md={4} key={team.id}>
                <Card sx={{ height: '100%' }}>
                  <CardActionArea component={Link} to={`/teams/${team.token}`} sx={{ height: '100%', p: 2 }}>
                    <Box sx={{ display: 'flex', alignItems: 'center', mb: team.description ? 1 : 0 }}>
                      <GroupIcon sx={{ mr: 1, color: 'text.secondary' }} />
                      <Typography variant="h6" component="h3" noWrap>{team.name}</Typography>
                    </Box>
                    {team.description && (
                      <Typography variant="body2" color="text.secondary" sx={{ wordBreak: 'break-word', display: '-webkit-box', WebkitLineClamp: 2, WebkitBoxOrient: 'vertical', overflow: 'hidden' }}>
                        {team.description}
                      </Typography>
                    )}
                  </CardActionArea>
                </Card>
              </Grid>
            ))}
          </Grid>
        </Box>
      )}
      <Typography variant="h5" component="h2" gutterBottom>投稿したコンテンツ</Typography>
      <Box sx={{ borderBottom: 1, borderColor: 'divider' }}>
        <Tabs ref={tabsRef} value={tabIndex === AURORA_SHARE_TAB && !auroraInstalled ? false : tabIndex} onChange={handleTabChange} aria-label="content tabs" variant="scrollable" scrollButtons="auto" allowScrollButtonsMobile sx={{ '& .MuiTab-root': { minWidth: { xs: 0, sm: 90 }, px: { xs: 1.5, sm: 2 } } }}>
          <Tab label="すべて" />
          <Tab label="動画" />
          <Tab label="ゲーム" />
          <Tab label="静的サイト" />
          <Tab label="音楽" />
          {auroraInstalled && <Tab label="ほかの鯖" title="ほかの鯖（Aurora-Link）に見せる作品" value={AURORA_SHARE_TAB} />}
        </Tabs>
      </Box>
      <Box sx={{ pt: 3 }}>
        {tabIndex === 0 && renderContentCards(allMyContents)}
        {tabIndex === 1 && renderContentCards(videos)}
        {tabIndex === 2 && renderContentCards(games)}
        {tabIndex === 3 && renderContentCards(staticSites)}
        {tabIndex === 4 && renderContentCards(music)}
        {tabIndex === AURORA_SHARE_TAB && auroraInstalled && (
          <AuroraShareList emptyText="全体公開の作品はまだありません。公開した作品がここに並び、✓ でほかの鯖に見せるかを選べます。" />
        )}
      </Box>
    </Container>
  );
};

export default MyPage;