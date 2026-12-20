import { useState, useEffect, useCallback } from 'react';
import { useParams, useNavigate } from 'react-router-dom';
import { CARD_GRID_SX } from '../components/cardGrid';
import {
  Container,
  Typography,
  Box,
  Paper,
  TextField,
  Button,
  Alert,
  CircularProgress,
  useTheme,
  Divider,
  Avatar,
  Chip,
  IconButton,
  Tooltip,
  Tabs,
  Tab,
  Card,
  CardMedia,
  CardContent,
  CardActions,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  FormControlLabel,
  Switch,
} from '@mui/material';
import MenuItem from '@mui/material/MenuItem';
import DeleteIcon from '@mui/icons-material/Delete';
import EditIcon from '@mui/icons-material/Edit';
import GroupIcon from '@mui/icons-material/Group';
import SearchIcon from '@mui/icons-material/Search';
import VideoIcon from '@mui/icons-material/PlayArrow';
import GamesIcon from '@mui/icons-material/SportsEsports';
import WebIcon from '@mui/icons-material/Web';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import LockIcon from '@mui/icons-material/Lock';
import PublicIcon from '@mui/icons-material/Public';
import PersonIcon from '@mui/icons-material/Person';
import {
  teamApi,
  Team,
  TeamMember,
  JoinRequest,
  TEAM_ROLE_RANK,
  TEAM_ROLES,
  canGrantTeamRole,
  canManageTeamMember,
  contentApi,
  TeamContentItem,
  TeamContentType,
  CONTENT_LINKS,
} from '../api/team';
import { useAuth } from '../context/AuthContext';
import { AuroraSharePanel } from '../components/AuroraShareCheckbox';
import axios from 'axios';

// チームロールの内部値と画面表示名の対応（owner=ホスト、admin=オペレーター、member=メンバー）
const ROLE_LABEL: Record<string, string> = { owner: 'ホスト', admin: 'オペレーター', member: 'メンバー' };

// メンバー操作（ロール変更・削除・退出）の失敗メッセージ。
// HTTP ステータスごとに理由を示し、該当しなければ fallback を返す。
const memberErrorMessage = (err: any, fallback: string): string => {
  const status = err?.response?.status;
  if (status === 409) {
    return 'チームの最後のホストは退出できません。先に他のメンバーにホスト権限を付与するか、チームを削除してください。';
  }
  if (status === 403) {
    return '権限が不足しています。自分より弱いロールのメンバーだけを変更・削除でき、付与できるのも自分より弱いロールだけです。';
  }
  if (status === 404) return '対象のメンバーが見つかりません。';
  return fallback;
};

// 画面上部に並べるタブの定義（key は activeTab の値として使う）
const TABS: { key: string; label: string }[] = [
  { key: 'all', label: 'すべて' },
  { key: 'videos', label: '動画' },
  { key: 'games', label: 'ゲーム' },
  { key: 'sites', label: 'サイト' },
  { key: 'music', label: '音楽' },
  { key: 'members', label: 'メンバー' },
];

// コンテンツ一覧を取得するタブ（「すべて」と「メンバー」以外）
const CONTENT_TAB_KEYS: TeamContentType[] = ['videos', 'games', 'sites', 'music'];

// サムネを強制的に取得するためのキャッシュバスタ（アップロード後に旧画像が混入するのを防止）。
// 注: 付与する v= の値は URL 自体から作るため、URL が変わらない限りクエリも同じになる。
const withCacheBuster = (url: string | null | undefined): string | undefined => {
  if (!url) return undefined;
  const sep = url.includes('?') ? '&' : '?';
  return `${url}${sep}v=${encodeURIComponent(url)}`;
};

/**
 * チーム詳細ページ（/teams/:token）。
 * チーム情報とメンバーを取得し、タブで投稿コンテンツ（動画・ゲーム・サイト・音楽）とメンバー管理を切り替える。
 * 自分のロールに応じて、投稿の検索、メンバーのロール変更・削除、参加リクエストの承認、
 * チーム設定の変更・チーム削除などの操作を出し分ける。
 */


const TeamDetailPage = () => {
  // URL のチームトークン（チーム ID ではない）
  const { token } = useParams<{ token: string }>();
  const { user, isAuthenticated } = useAuth();
  const navigate = useNavigate();
  const theme = useTheme();

  // チーム本体とメンバー一覧、画面全体の読み込み・エラー状態
  const [team, setTeam] = useState<Team | null>(null);
  const [members, setMembers] = useState<TeamMember[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  // アクティブタブ
  const [activeTab, setActiveTab] = useState('all');

// メンバー

  // チーム設定
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [autoApprove, setAutoApprove] = useState(false);
  const [isPublic, setIsPublic] = useState(false);
  const [savingSettings, setSavingSettings] = useState(false);
  const [settingsMessage, setSettingsMessage] = useState('');
  const [teamName, setTeamName] = useState('');
  const [teamDescription, setTeamDescription] = useState('');
  const [allowMemberInvite, setAllowMemberInvite] = useState(false);

  // 参加リクエスト管理
  const [joinRequests, setJoinRequests] = useState<JoinRequest[]>([]);
  const [joinRequestsLoading, setJoinRequestsLoading] = useState(false);
  const [joinMessage, setJoinMessage] = useState('');

  // コンテンツ（動画/ゲーム/サイト/音楽）
  const [contentSearch, setContentSearch] = useState<Record<TeamContentType, string>>({
    videos: '',
    games: '',
    sites: '',
    music: '',
  });
  const [videos, setVideos] = useState<TeamContentItem[]>([]);
  const [games, setGames] = useState<TeamContentItem[]>([]);
  const [staticSites, setStaticSites] = useState<TeamContentItem[]>([]);
  const [music, setMusic] = useState<TeamContentItem[]>([]);
  const [contentLoading, setContentLoading] = useState(false);
  const [contentError, setContentError] = useState('');
  // ユーザー ID → ユーザー名のキャッシュ（投稿者・メンバー・参加リクエストの表示に共用）
  const [usernames, setUsernames] = useState<Record<string, string>>({});

  // メンバー一覧から自分のロールを求める（未所属・未ログインなら空文字）
  const myRole = (() => {
    if (!user) return '';
    const m = members.find((x) => x.user_id === user.userID);
    return m ? m.role : '';
  })();
  // ロールの強さに応じた操作可否（画面表示の出し分けに使う。最終的な権限判定は team-service が行う）
  // canPost: member 以上 / canManageMembers: admin 以上 / canManageTeam: owner のみ
  const canPost = !!myRole && TEAM_ROLE_RANK[myRole] >= TEAM_ROLE_RANK.member;
  const canManageMembers = !!myRole && TEAM_ROLE_RANK[myRole] >= TEAM_ROLE_RANK.admin;
  const canManageTeam = !!myRole && TEAM_ROLE_RANK[myRole] >= TEAM_ROLE_RANK.owner;

  /**
   * チーム情報とメンバー一覧を読み込み、非公開チームへのアクセス可否を判定する。
   * ロール変更・設定保存・参加などの後にも呼び直して画面を最新化する。
   */
  const load = useCallback(async () => {
    setLoading(true);
    setError('');
    try {
      // 1. チーム情報を取得する
      const teamRes = await teamApi.get(token!);
      setTeam(teamRes.data);

      // 2. メンバー一覧を先に取得する。非公開チームのアクセス判定は myRole に依存するため、
      // members が空の段階で判定するとメンバー（ホスト含む）でも閲覧不可になってしまう。
      let role = '';
      await teamApi.listMembers(token!).then((r) => {
        const list = r.data || [];
        setMembers(list);
        const m = list.find((x) => x.user_id === user?.userID);
        role = m ? m.role : '';
      }).catch(() => {});

      // 3. 非公開チームでメンバー以外（または未認証）は閲覧不可
      if (!teamRes.data.is_public) {
        if (!isAuthenticated || !role) {
          setError('このチームは非公開です。メンバーがログインしてください。');
          setLoading(false);
          return;
        }
      }
    } catch (err: any) {
      // チーム取得失敗時は HTTP ステータスに応じたメッセージを出す
      if (err.response?.status === 401) {
        setError('このチームを閲覧するにはログインが必要です。');
      } else if (err.response?.status === 403) {
        setError('このチームを閲覧する権限がありません。');
      } else if (err.response?.status === 404) {
        setError('チームが見つかりません。');
      } else {
        setError('チームを取得できませんでした。');
      }
    } finally {
      setLoading(false);
    }
  }, [token, isAuthenticated, user?.userID]);

  // 初回表示時、およびトークン・ログイン状態が変わったときに読み込む
  useEffect(() => {
    load();
  }, [load]);

  // 投稿者の名前を一括取得（詳細ページと同じく /api/profile/:id を使用）。
  // uploader_id（コンテンツ）か user_id（メンバー・参加リクエスト）を重複なく集めて並行取得し、キャッシュへマージする。
  // 個別の取得失敗は空の名前として扱い、他の名前の取得は続ける。
  const loadUsernames = useCallback(async (items: Array<{ uploader_id?: string | null; user_id?: string | null }>) => {
    const ids = Array.from(new Set(items.map((it) => it.uploader_id ?? it.user_id).filter(Boolean) as string[]));
    if (ids.length === 0) return;
    try {
      const resps = await Promise.all(
        ids.map((id) => axios.get<{ username: string }>(`/api/profile/${id}`).catch(() => ({ data: { username: '' } })))
      );
      const map: Record<string, string> = {};
      resps.forEach((r, i) => {
        const uname = r.data?.username?.trim();
        if (uname) map[ids[i]] = uname;
      });
      setUsernames((prev) => ({ ...prev, ...map }));
    } catch {
      // 名前取得失敗時はカード側でuploader_idを表示
    }
  }, []);

  // コンテンツ一覧取得。種別ごとの API を検索語付きで呼び、結果を対応する state に入れて投稿者名も取得する。
  // contentSearch を依存に持つため、検索語が変わるたびに関数が作り直され、下の effect で再取得される。
  // optional が true なら、失敗しても一覧全体のエラーにせず、その種別を空にする（「すべて」タブの音楽に使う）。
  const loadContent = useCallback(
    async (type: TeamContentType, optional = false) => {
      if (!token) return;
      setContentLoading(true);
      setContentError('');
      try {
        const search = contentSearch[type];
        if (type === 'videos') {
          const r = await contentApi.listVideos(token, search);
          setVideos(r.data || []);
          void loadUsernames(r.data || []);
        } else if (type === 'games') {
          const r = await contentApi.listGames(token, search);
          setGames(r.data || []);
          void loadUsernames(r.data || []);
        } else if (type === 'sites') {
          const r = await contentApi.listStaticSites(token, search);
          setStaticSites(r.data || []);
          void loadUsernames(r.data || []);
        } else {
          const r = await contentApi.listMusic(token, search);
          setMusic(r.data || []);
          void loadUsernames(r.data || []);
        }
      } catch (err: any) {
        if (optional) {
          console.warn(`Failed to load team ${type}:`, err);
          if (type === 'music') setMusic([]);
        } else {
          setContentError('一覧の取得に失敗しました。');
        }
      } finally {
        setContentLoading(false);
      }
    },
    [token, contentSearch, loadUsernames]
  );

  // タブ切り替え・検索語変更時にコンテンツを読み込む。「すべて」タブでは4種類をまとめて取得する。
  // 注: 4種類が同じ contentLoading を共有するため、最初に終わった取得でローディング表示が消える。
  useEffect(() => {
    if (activeTab === 'all') {
      Promise.all([
        loadContent('videos'),
        loadContent('games'),
        loadContent('sites'),
        // 音楽は新しく足したサービスなので、読めなくてもほかの 3 種類は出す（トップ・マイページと同じ扱い）
        loadContent('music', true),
      ]);
    } else if (CONTENT_TAB_KEYS.includes(activeTab as TeamContentType)) {
      loadContent(activeTab as TeamContentType);
    }
  }, [activeTab, loadContent]);

  // メンバーと参加リクエストの名前を取得
  useEffect(() => {
    if (members.length > 0) void loadUsernames(members);
  }, [members, loadUsernames]);

  useEffect(() => {
    if (joinRequests.length > 0) void loadUsernames(joinRequests);
  }, [joinRequests, loadUsernames]);

  // メンバー操作の失敗理由などを表示するメッセージ
  const [memberMessage, setMemberMessage] = useState('');

  // メンバーのロールを変更する。メンバー追加 API に新しいロールを送って更新し、成功したら再読み込みする。
  // ホスト権限の付与は取り消せなくなるため、事前に確認ダイアログを出す。
  const handleRoleChange = async (userId: string, role: string) => {
    setMemberMessage('');
    if (role === 'owner' && !window.confirm('このメンバーにホスト権限を付与しますか？付与した後は、あなたからこのメンバーのロールを変更・削除できなくなります。')) {
      return;
    }
    try {
      await teamApi.addMember(token!, userId, role);
      await load();
    } catch (err: any) {
      setMemberMessage(memberErrorMessage(err, '権限変更に失敗しました。'));
    }
  };

  // 確認ダイアログの後に指定メンバーをチームから削除する
  const handleRemoveMember = async (userId: string) => {
    if (window.confirm('このメンバーを削除しますか？')) {
      setMemberMessage('');
      try {
        await teamApi.removeMember(token!, userId);
        await load();
      } catch (err: any) {
        console.error(err);
        setMemberMessage(memberErrorMessage(err, 'メンバー削除に失敗しました。'));
      }
    }
  };

  // 自分が唯一のホストかどうか。最後のホストが抜けると管理者不在になるため、退出ボタンを無効化する
  const ownerCount = members.filter((m) => m.role === 'owner').length;
  const isLastOwner = myRole === 'owner' && ownerCount <= 1;

  // 自分をメンバーから削除してチームを退出し、一覧へ戻る。
  // 最後のホストの場合は API を呼ばずに、サーバーの 409 と同じメッセージを表示する。
  const handleLeaveTeam = async () => {
    if (!user) return;
    if (isLastOwner) {
      setMemberMessage(memberErrorMessage({ response: { status: 409 } }, ''));
      return;
    }
    if (!window.confirm('このチームから退出しますか？')) return;
    setMemberMessage('');
    try {
      await teamApi.removeMember(token!, user.userID);
      navigate('/teams');
    } catch (err: any) {
      setMemberMessage(memberErrorMessage(err, 'チームからの退出に失敗しました。'));
    }
  };

  // 確認ダイアログの後にチームを削除し、一覧へ戻る
  const handleDeleteTeam = () => {
    if (window.confirm('このチームを削除しますか？関連する投稿もすべて削除されます。')) {
      teamApi.deleteTeam(token!).then(() => navigate('/teams')).catch(() => setError('チーム削除に失敗しました。'));
    }
  };

  // 参加リクエスト一覧の取得
  const loadJoinRequests = async () => {
    setJoinRequestsLoading(true);
    try {
      const r = await teamApi.listJoinRequests(token!);
      setJoinRequests(r.data || []);
    } catch (err) {
      console.error(err);
    } finally {
      setJoinRequestsLoading(false);
    }
  };

  // 現在のチーム情報を入力欄へ写してから設定ダイアログを開く
  const openSettings = () => {
    if (!team) return;
    setTeamName(team.name);
    setTeamDescription(team.description || '');
    setAutoApprove(team.auto_approve);
    setIsPublic(team.is_public);
    setAllowMemberInvite(!!team.allow_member_invite);
    setSettingsMessage('');
    setSettingsOpen(true);
  };

  // 設定ダイアログの内容を保存し、成功したらチーム情報を再読み込みする（ダイアログは開いたまま）
  const saveSettings = async () => {
    setSavingSettings(true);
    setSettingsMessage('');
    try {
      await teamApi.update(token!, { name: teamName, description: teamDescription, is_public: isPublic, auto_approve: autoApprove, allow_member_invite: allowMemberInvite });
      setSettingsMessage('設定を保存しました。');
      await load();
    } catch (err: any) {
      setSettingsMessage(err.response?.data?.error || '保存に失敗しました。');
    } finally {
      setSavingSettings(false);
    }
  };

  // 参加リクエストを承認または拒否し、リクエスト一覧を再取得する
  const handleReviewJoinRequest = async (requestId: string, action: 'approve' | 'reject') => {
    try {
      await teamApi.reviewJoinRequest(token!, requestId, action);
      setJoinMessage(action === 'approve' ? '参加リクエストを承認しました。' : '参加リクエストを拒否しました。');
      await loadJoinRequests();
    } catch (err: any) {
      setJoinMessage(err.response?.data?.error || '処理に失敗しました。');
    }
  };

  // チームへの参加を申し込む。未ログインならログインページへ遷移する。
  // 応答の status（承認待ち／参加済み／即時参加）やエラーのステータスに応じてメッセージを出し分ける。
  const handleJoin = async () => {
    if (!isAuthenticated) {
      navigate('/login');
      return;
    }
    setJoinMessage('参加リクエストを送信しています...');
    try {
      const r = await teamApi.join(token!);
      if (r.data?.status === 'pending') {
        setJoinMessage('参加リクエストを送信しました。ホストまたはオペレーターの承認をお待ちください。');
      } else if (r.data?.status === 'already_member') {
        setJoinMessage('既にこのチームのメンバーです。');
      } else {
        setJoinMessage('チームに参加しました。');
      }
      await load();
    } catch (err: any) {
      const status = err.response?.status;
      if (status === 409) {
        setJoinMessage('既に参加リクエストを送信済みです。承認をお待ちください。');
      } else if (status === 403) {
        setJoinMessage('非公開チームには参加リクエストを送れません。');
      } else if (status === 401) {
        setJoinMessage('参加するにはログインが必要です。');
      } else {
        setJoinMessage('参加に失敗しました。');
      }
    }
  };

  // メンバータブを開いたら、admin 以上は参加リクエスト一覧を取得する
  useEffect(() => {
    if (activeTab === 'members' && canManageMembers) {
      void loadJoinRequests();
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeTab, canManageMembers, token]);

  // コンテンツ削除。種別ごとの削除 API を呼び、成功したらその種別の一覧を再取得する
  const handleDeleteContent = async (type: TeamContentType, id: string) => {
    if (!window.confirm('このコンテンツを削除しますか？')) return;
    try {
      if (type === 'videos') {
        await contentApi.deleteVideo(id);
      } else if (type === 'games') {
        await contentApi.deleteGame(id);
      } else if (type === 'sites') {
        await contentApi.deleteStaticSite(id);
      } else {
        await contentApi.deleteMusic(id);
      }
      await loadContent(type);
    } catch (err: any) {
      setError('削除に失敗しました。');
    }
  };

  // カードのサムネイルを描画する。動画は thumbnail_path、ゲーム/サイトは thumbnail_url、音楽は cover_path を使い、無ければ代替表示にする。
  // 音楽のジャケットは正方形なので、切り取らずに全体を見せる
  const renderContentThumbnail = (type: TeamContentType, item: TeamContentItem) => {
    const thumb = item.thumbnail_path || item.thumbnail_url || item.cover_path;
    if (thumb) {
      return <CardMedia component="img" image={withCacheBuster(thumb)} alt={item.title} sx={type === 'music' ? { aspectRatio: '16 / 9', objectFit: 'contain', bgcolor: 'black' } : { aspectRatio: '16 / 9', objectFit: 'cover' }} />;
    }
    return (
      <Box sx={{ aspectRatio: '16 / 9', display: 'flex', alignItems: 'center', justifyContent: 'center', bgcolor: 'action.hover' }}>
        <Typography color="text.secondary">サムネイルなし</Typography>
      </Box>
    );
  };

  // コンテンツのカード一覧を描画する。カードをクリックすると詳細ページへ遷移し、
  // 投稿者本人には編集ボタン、ホストには削除ボタンを出す（ボタンはクリックがカードへ伝わらないよう stopPropagation する）
  const renderContentGrid = (type: TeamContentType, items: TeamContentItem[]) => {
    const link = CONTENT_LINKS[type];
    return (
      <Box sx={CARD_GRID_SX}>
        {items.map((item) => (
          <Box key={`${type}-${item.id}`}>
            <Card
                component="div"
                onClick={() => navigate(link.detail(item.id))}
                sx={{
                  display: 'flex',
                  flexDirection: 'column',
                  height: '100%',
                  textDecoration: 'none',
                  color: 'inherit',
                  border: `1px solid ${theme.palette.divider}`,
                  borderRadius: 1,
                  '&:hover': { boxShadow: theme.shadows[4] },
                  cursor: 'pointer',
                }}
              >
                {renderContentThumbnail(type, item)}
                <CardContent sx={{ flexGrow: 1 }}>
                  <Typography variant="h6" component="div" noWrap title={item.title}>
                    {item.title}
                  </Typography>
                  {/* 音楽はアーティスト名があれば曲名の下に出す */}
                  {type === 'music' && item.artist && (
                    <Typography variant="body2" color="text.secondary" noWrap title={item.artist}>
                      {item.artist}
                    </Typography>
                  )}
                  <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5, whiteSpace: 'pre-wrap', wordBreak: 'break-word', maxHeight: 60, overflow: 'hidden' }}>
                    {item.description || '説明はありません。'}
                  </Typography>
                  <Chip size="small" label={item.status} sx={{ mt: 1 }} color={item.status === 'public' ? 'success' : 'default'} />
                </CardContent>
                <CardActions sx={{ mt: 'auto', alignItems: 'center' }}>
                  <Box sx={{ display: 'flex', alignItems: 'center', flexGrow: 1, minWidth: 0, mr: 1 }}>
                    <PersonIcon sx={{ fontSize: 16, mr: 0.5, color: 'text.secondary' }} />
                    <Typography variant="body2" noWrap sx={{ flexGrow: 1, minWidth: 0 }} title={usernames[item.uploader_id ?? ''] || item.uploader_id || undefined}>
                      {usernames[item.uploader_id ?? ''] || '投稿者不明'}
                    </Typography>
                  </Box>
                  {item.uploader_id === user?.userID && (
                    <Button size="small" onClick={(e) => { e.stopPropagation(); navigate(link.edit(item.id)); }} startIcon={<EditIcon />}>
                      編集
                    </Button>
                  )}
                  {canManageTeam && (
                    <Button
                      size="small"
                      color="error"
                      startIcon={<DeleteIcon />}
                      onClick={(e) => {
                        e.stopPropagation();
                        handleDeleteContent(type, item.id);
                      }}
                    >
                      削除
                    </Button>
                  )}
                </CardActions>
              </Card>
          </Box>
        ))}
      </Box>
    );
  };

  // チーム情報の読み込み中はスピナーだけを表示する
  if (loading) {
    return (
      <Container maxWidth="sm" sx={{ py: 8, display: 'flex', justifyContent: 'center' }}>
        <CircularProgress />
      </Container>
    );
  }

  return (
    <Container maxWidth="lg" sx={{ py: { xs: 2, sm: 6 } }}>
      {/* エラー表示。「権限」を含むメッセージは警告扱いにして鍵アイコンを付ける */}
      {error && (
        <Alert severity={error.includes('権限') ? 'warning' : 'error'} sx={{ mb: 2 }}>
          {error.includes('権限') && <LockIcon sx={{ mr: 1, verticalAlign: 'middle' }} />}
          {error}
        </Alert>
      )}

      {/* エラーが無いときだけチームの内容を表示する */}
      {team && !error && (
        <>
          {/* ヘッダー: チーム名・公開区分・説明と、ロールに応じた操作ボタン */}
<Paper sx={{ p: { xs: 2, sm: 3 }, mb: 3, borderTop: `4px solid ${theme.palette.primary.main}` }}>
             {/* スマホではチーム名の下に操作ボタンを並べる */}
             <Box sx={{ display: 'flex', flexDirection: { xs: 'column', sm: 'row' }, alignItems: { xs: 'stretch', sm: 'flex-start' }, justifyContent: 'space-between', gap: 2 }}>
               <Box sx={{ minWidth: 0, flexGrow: 1 }}>
                 <Typography variant="h4" component="h1" fontWeight="bold" noWrap title={team.name}>{team.name}</Typography>
                <Box sx={{ display: 'flex', alignItems: 'center', mt: 1, mb: 1 }}>
                  <Chip size="small" icon={team.is_public ? <PublicIcon /> : <LockIcon />} label={team.is_public ? '公開チーム' : '非公開チーム'} sx={{ ml: 1 }} />
                </Box>
                {team.description && (
                  <Typography color="text.secondary" sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                    {team.description}
                  </Typography>
                )}
              </Box>
              {/* ホストにはチーム設定・削除ボタンを出す */}
              {canManageTeam && (
                <>
                  <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 1, mr: { xs: 0, sm: 1 }, flexShrink: 0 }}>
                    <Button variant="contained" size="small" onClick={openSettings} startIcon={<EditIcon />} color="primary">
                      チーム設定
                    </Button>
                    <Button variant="contained" size="small" onClick={handleDeleteTeam} startIcon={<DeleteIcon />} color="error">
                      チームを削除
                    </Button>
                  </Box>
                  {!canPost && team?.is_public && (
                    <Button size="small" variant="outlined" startIcon={<GroupIcon />} onClick={handleJoin}>
                      チームへ加入
                    </Button>
                  )}
                </>
              )}
              {/* 未所属のユーザーには公開チームへの加入ボタンを出す */}
              {!canManageTeam && !canPost && team?.is_public && (
                <Button size="small" variant="outlined" startIcon={<GroupIcon />} onClick={handleJoin}>
                  チームへ加入
                </Button>
              )}
            </Box>
          </Paper>

          {/* ほかの鯖（Aurora-Link）にも見せる。チームの owner・admin だけに出し、その場で保存する。
              公開チームのときだけ選べる（Aurora-Link が動いていない鯖では出ない） */}
          {canManageMembers && token && (
            <Box sx={{ mb: 3 }}>
              <AuroraSharePanel
                target={{ teamToken: token }}
                initial={!!team.aurora_share}
                selectable={team.is_public}
                disabledReason="非公開チームはほかの鯖に見せられません。チーム設定で公開チームにすると選べます。"
              />
            </Box>
          )}

          {/* 参加リクエスト関連の結果メッセージ */}
          {joinMessage && (
            <Alert severity="info" sx={{ mb: 2 }} onClose={() => setJoinMessage('')}>
              {joinMessage}
            </Alert>
          )}

          {/* タブ切り替え */}
<Paper sx={{ p: 1, mb: 2 }}>
            <Tabs
              value={activeTab}
              onChange={(_e, v) => setActiveTab(v)}
              variant="scrollable"
              scrollButtons="auto"
              sx={{ borderBottom: 1, borderColor: 'divider' }}
            >
              {TABS.map((t) => (
                <Tab key={t.key} value={t.key} label={t.label} />
              ))}
            </Tabs>
          </Paper>

{/* すべて（動画・ゲーム・サイト・音楽を種別ごとにまとめて表示） */}
           {activeTab === 'all' && (
             <>
               {contentLoading ? (
                 <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}><CircularProgress /></Box>
               ) : contentError ? (
                 <Alert severity="error">{contentError}</Alert>
               ) : (videos.length + games.length + staticSites.length + music.length) === 0 ? (
                 <Paper sx={{ p: 4, textAlign: 'center' }}>
                   <Typography color="text.secondary">まだ投稿物がありません。</Typography>
                 </Paper>
               ) : (
                 <>
                   {videos.length > 0 && (
                     <Box sx={{ mb: 4 }}>
                       <Typography variant="h6" gutterBottom sx={{ display: 'flex', alignItems: 'center' }}>
                         <VideoIcon sx={{ mr: 1 }} /> 動画 ({videos.length})
                       </Typography>
                       {renderContentGrid('videos', videos)}
                     </Box>
                   )}
                   {games.length > 0 && (
                     <Box sx={{ mb: 4 }}>
                       <Typography variant="h6" gutterBottom sx={{ display: 'flex', alignItems: 'center' }}>
                         <GamesIcon sx={{ mr: 1 }} /> ゲーム ({games.length})
                       </Typography>
                       {renderContentGrid('games', games)}
                     </Box>
                   )}
                   {staticSites.length > 0 && (
                     <Box sx={{ mb: 4 }}>
                       <Typography variant="h6" gutterBottom sx={{ display: 'flex', alignItems: 'center' }}>
                         <WebIcon sx={{ mr: 1 }} /> サイト ({staticSites.length})
                       </Typography>
                       {renderContentGrid('sites', staticSites)}
                     </Box>
                   )}
                   {music.length > 0 && (
                     <Box sx={{ mb: 4 }}>
                       <Typography variant="h6" gutterBottom sx={{ display: 'flex', alignItems: 'center' }}>
                         <MusicNoteIcon sx={{ mr: 1 }} /> 音楽 ({music.length})
                       </Typography>
                       {renderContentGrid('music', music)}
                     </Box>
                   )}
                 </>
               )}
             </>
           )}

          {/* 動画（検索欄は投稿権限のあるメンバーにだけ表示する） */}
          {activeTab === 'videos' && (
            <>
              {canPost && (
                <>
                  <Box sx={{ mb: 2 }}>
                    <TextField
                      fullWidth
                      size="small"
                      placeholder="動画を検索..."
                      value={contentSearch.videos}
                      onChange={(e) => setContentSearch((prev) => ({ ...prev, videos: e.target.value }))}
InputProps={{ startAdornment: <SearchIcon sx={{ mr: 1, color: 'text.secondary' }} />, endAdornment: <></> }}
                      />
                    </Box>
                  </>
                )}
              {contentLoading ? (
                <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}><CircularProgress /></Box>
              ) : contentError ? (
                <Alert severity="error">{contentError}</Alert>
              ) : videos.length === 0 ? (
                <Paper sx={{ p: 4, textAlign: 'center' }}>
                  <Typography color="text.secondary">まだ動画がありません。</Typography>
                </Paper>
              ) : (
                renderContentGrid('videos', videos)
              )}
            </>
          )}

          {/* ゲーム */}
          {activeTab === 'games' && (
            <>
              {canPost && (
                <Box sx={{ mb: 2 }}>
                  <TextField
                    fullWidth
                    size="small"
                    placeholder="ゲームを検索..."
                    value={contentSearch.games}
                    onChange={(e) => setContentSearch((prev) => ({ ...prev, games: e.target.value }))}
                    InputProps={{ startAdornment: <SearchIcon sx={{ mr: 1, color: 'text.secondary' }} /> }}
                  />
                </Box>
              )}
              {contentLoading ? (
                <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}><CircularProgress /></Box>
              ) : contentError ? (
                <Alert severity="error">{contentError}</Alert>
              ) : games.length === 0 ? (
                <Paper sx={{ p: 4, textAlign: 'center' }}>
                  <Typography color="text.secondary">まだゲームがありません。</Typography>
                </Paper>
              ) : (
                renderContentGrid('games', games)
              )}
            </>
          )}

          {/* 静的サイト */}
          {activeTab === 'sites' && (
            <>
              {canPost && (
                <Box sx={{ mb: 2 }}>
                  <TextField
                    fullWidth
                    size="small"
                    placeholder="サイトを検索..."
                    value={contentSearch.sites}
                    onChange={(e) => setContentSearch((prev) => ({ ...prev, sites: e.target.value }))}
                    InputProps={{ startAdornment: <SearchIcon sx={{ mr: 1, color: 'text.secondary' }} /> }}
                  />
                </Box>
              )}
              {contentLoading ? (
                <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}><CircularProgress /></Box>
              ) : contentError ? (
                <Alert severity="error">{contentError}</Alert>
              ) : staticSites.length === 0 ? (
                <Paper sx={{ p: 4, textAlign: 'center' }}>
                  <Typography color="text.secondary">まだサイトがありません。</Typography>
                </Paper>
              ) : (
                renderContentGrid('sites', staticSites)
              )}
            </>
          )}

          {/* 音楽 */}
          {activeTab === 'music' && (
            <>
              {canPost && (
                <Box sx={{ mb: 2 }}>
                  <TextField
                    fullWidth
                    size="small"
                    placeholder="曲名・アーティストで検索..."
                    value={contentSearch.music}
                    onChange={(e) => setContentSearch((prev) => ({ ...prev, music: e.target.value }))}
                    InputProps={{ startAdornment: <SearchIcon sx={{ mr: 1, color: 'text.secondary' }} /> }}
                  />
                </Box>
              )}
              {contentLoading ? (
                <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}><CircularProgress /></Box>
              ) : contentError ? (
                <Alert severity="error">{contentError}</Alert>
              ) : music.length === 0 ? (
                <Paper sx={{ p: 4, textAlign: 'center' }}>
                  <Typography color="text.secondary">まだ音楽がありません。</Typography>
                </Paper>
              ) : (
                renderContentGrid('music', music)
              )}
            </>
          )}

{/* メンバー */}
{activeTab === 'members' && (
              <>
                {/* オペレーター以上には承認待ちの参加リクエストを表示する */}
                {canManageMembers && (
                <>
                  <Typography variant="h6" gutterBottom>参加リクエスト管理</Typography>
                  {joinRequestsLoading ? (
                    <CircularProgress size={20} />
                  ) : joinRequests.filter((r) => r.status === 'pending').length === 0 ? (
                    <Alert severity="info">参加リクエストはありません。</Alert>
                  ) : (
                    joinRequests.filter((r) => r.status === 'pending').map((r) => (
                      <Box key={r.id} sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', justifyContent: 'space-between', gap: 1, py: 1 }}>
                        <Box sx={{ display: 'flex', alignItems: 'center', minWidth: 0 }}>
                          <Avatar sx={{ width: 32, height: 32, mr: 1 }}>{(r.user_id || '?').charAt(0).toUpperCase()}</Avatar>
                          <Typography variant="body2" noWrap title={usernames[r.user_id] || r.user_id}>{usernames[r.user_id] || r.user_id}</Typography>
                          <Chip size="small" label={r.status} sx={{ ml: 1 }} color={r.status === 'pending' ? 'warning' : 'default'} />
                        </Box>
                        <Box sx={{ display: 'flex', gap: 1 }}>
                          <Button size="small" color="success" onClick={() => handleReviewJoinRequest(r.id, 'approve')}>承認</Button>
                          <Button size="small" color="error" onClick={() => handleReviewJoinRequest(r.id, 'reject')}>拒否</Button>
                        </Box>
                      </Box>
                    ))
                  )}

                  <Divider sx={{ my: 2 }} />
                </>
              )}
              {/* メンバー一覧と退出ボタン */}
              <Box sx={{ mb: 2 }}>
                <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', justifyContent: 'space-between', gap: 1 }}>
                  <Typography variant="h6" gutterBottom>メンバー管理</Typography>
                  {/* 無効化したボタンでもツールチップが出るよう span で包む */}
                  {myRole && (
                    <Tooltip title={isLastOwner ? '最後のホストは退出できません。先にホスト権限を他のメンバーに付与するか、チームを削除してください。' : ''}>
                      <span>
                        <Button size="small" color="error" variant="outlined" onClick={handleLeaveTeam} disabled={isLastOwner}>
                          チームを退出
                        </Button>
                      </span>
                    </Tooltip>
                  )}
                </Box>
                {memberMessage && (
                  <Alert severity="warning" sx={{ my: 1 }} onClose={() => setMemberMessage('')}>
                    {memberMessage}
                  </Alert>
                )}
                {members.length === 0 ? (
                  <Alert severity="info">メンバーがいません。</Alert>
                ) : (
                  members.map((m) => {
                    const isSelf = m.user_id === user?.userID;
                    // 自分より弱いロールのメンバーだけ変更・削除できる（team-service と同じ規則）
                    const canManageThis = !isSelf && canManageTeamMember(myRole, m.role);
                    return (
                      <Box key={`${m.user_id}-${m.role}`} sx={{ display: 'flex', flexWrap: { xs: 'wrap', sm: 'nowrap' }, alignItems: 'center', justifyContent: 'space-between', py: 1, gap: 1, borderBottom: { xs: 1, sm: 0 }, borderColor: 'divider' }}>
                        {/* スマホでは名前の行を 1 行使い、権限の選択と削除ボタンは次の行に回す */}
                        <Box sx={{ display: 'flex', alignItems: 'center', flexGrow: 1, minWidth: 0, flexBasis: { xs: '100%', sm: 'auto' } }}>
                          <Avatar sx={{ width: 32, height: 32, mr: 1, flexShrink: 0 }}>{(m.user_id || '?').charAt(0).toUpperCase()}</Avatar>
                          <Box sx={{ minWidth: 0 }}>
                            <Typography variant="body1" fontWeight="bold" noWrap title={usernames[m.user_id] || m.user_id}>
                              {usernames[m.user_id] || m.user_id}
                            </Typography>
                            <Typography variant="caption" color="text.secondary" noWrap>
                              {m.user_id}
                            </Typography>
                          </Box>
                          <Chip size="small" label={ROLE_LABEL[m.role] || m.role} sx={{ ml: 1 }} />
                        </Box>
                        {/* ロール選択。選択肢は現在のロールと自分が付与できるロールに限る */}
                        {canManageMembers && (
                          <TextField
                            select
                            size="small"
                            value={m.role}
                            disabled={!canManageThis}
                            onChange={(e) => {
                              if (e.target.value !== m.role) handleRoleChange(m.user_id, e.target.value);
                            }}
                            sx={{ minWidth: 150, flexGrow: { xs: 1, sm: 0 } }}
                            label="権限"
                          >
                            {TEAM_ROLES.filter((r) => r === m.role || canGrantTeamRole(myRole, r)).map((r) => (
                              <MenuItem key={r} value={r}>{ROLE_LABEL[r]}</MenuItem>
                            ))}
                          </TextField>
                        )}
                        {canManageThis && (
                          <Tooltip title="メンバーを削除">
                            <IconButton onClick={() => handleRemoveMember(m.user_id)} size="small">
                              <DeleteIcon fontSize="small" />
                            </IconButton>
                          </Tooltip>
                        )}
                      </Box>
                    );
                  })
                )}
              </Box>
            </>
          )}
        </>
      )}

      <Box sx={{ mt: 3 }}>
        <Button onClick={() => navigate('/teams')}>← チーム一覧に戻る</Button>
      </Box>

      {/* チーム設定ダイアログ */}
      <Dialog open={settingsOpen} onClose={() => setSettingsOpen(false)} maxWidth="xs" fullWidth PaperProps={{ sx: { maxHeight: 'calc(100vh - 100px)', overflow: 'auto' } }}>
        <DialogTitle>チーム設定</DialogTitle>
        <DialogContent sx={{ pt: '12px !important' }}>
          <TextField
            label="チーム名"
            fullWidth
            size="small"
            value={teamName}
            onChange={(e) => setTeamName(e.target.value)}
            sx={{ mb: 2, overflow: 'visible', '& .MuiInputBase-root': { overflow: 'visible' } }}
          />
          <TextField
            label="チーム説明"
            fullWidth
            size="small"
            multiline
            rows={3}
            value={teamDescription}
            onChange={(e) => setTeamDescription(e.target.value)}
          />
          <FormControlLabel
            control={
              <Switch
                checked={isPublic}
                onChange={(e) => setIsPublic(e.target.checked)}
              />
            }
            label="公開チームにする（誰でも閲覧可）"
          />
          <Box sx={{ mt: 2 }}>
            <FormControlLabel
              control={
                <Switch
                  checked={autoApprove}
                  onChange={(e) => setAutoApprove(e.target.checked)}
                  disabled={!isPublic}
                />
              }
              label="参加を自動承認する（公開チームのみ）"
            />
            {!isPublic && (
              <Typography variant="caption" color="text.secondary">
                非公開チームでは参加リクエストを手動で承認する必要があります。
              </Typography>
            )}
          </Box>
          <FormControlLabel
            control={
              <Switch
                checked={allowMemberInvite}
                onChange={(e) => setAllowMemberInvite(e.target.checked)}
              />
            }
            label="メンバーへの招待URL共有を許可する"
          />
          <Typography variant="caption" color="text.secondary">
            ONにすると、ホスト以外のメンバーも招待URLを共有できます。
          </Typography>
          {settingsMessage && <Alert severity="info" sx={{ mt: 2 }}>{settingsMessage}</Alert>}
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setSettingsOpen(false)}>キャンセル</Button>
          <Button variant="contained" onClick={saveSettings} disabled={savingSettings}>保存</Button>
        </DialogActions>
      </Dialog>
    </Container>
  );
};

export default TeamDetailPage;