import { useEffect, useState } from 'react';
import { Link as RouterLink, useLocation, useParams } from 'react-router-dom';
import axios from 'axios';
import { Alert, Box, Button, Chip, CircularProgress, Container, Paper, Stack, Typography } from '@mui/material';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import GroupsIcon from '@mui/icons-material/Groups';
import HubIcon from '@mui/icons-material/Hub';
import {
  AuroraTeam,
  AuroraTeamPost,
  NOT_IN_USE_TEXT,
  auroraApi,
  auroraTeamErrorText,
  formatDate,
  formatNodeId,
  isCoreMissing,
  isNodeId,
  isTeamToken,
} from '../api/aurora';
import { teamMemberText } from '../components/AuroraTeamCard';

/** RFC3339 の日時を日時の文字列にする（読めなければ空）。 */
const formatDateTime = (s: string): string => {
  const t = Date.parse(s);
  return Number.isNaN(t) ? '' : new Date(t).toLocaleString('ja-JP');
};

/**
 * Aurora-Link でつながっている鯖の公開チームのページ（/aurora/:node/teams/:token。Docs/AuroraLink.md 4.15.6）。
 * 名前・説明・メンバーの数・作った日と、投稿の一覧（題・投稿者の表示名・日時・本文）を出す。読むだけ（加入・投稿のボタンは出さない）。
 * 相手の鯖が書いた文字は、文字としてだけ出す（HTML として解釈しない・リンクにしない。改行は保つ）。
 */
const AuroraTeamPage = () => {
  const { node = '', token = '' } = useParams<{ node: string; token: string }>();
  // チームの一覧（/teams）から開いたときは、そこへ戻る
  const location = useLocation();
  const fromTeams = (location.state as { from?: unknown } | null)?.from === 'teams';
  // URL の形が違えば API を呼ばずに「見つかりません」
  const valid = isNodeId(node) && isTeamToken(token);

  const [team, setTeam] = useState<AuroraTeam | null>(null);
  const [loading, setLoading] = useState(valid);
  const [error, setError] = useState('');
  const [posts, setPosts] = useState<AuroraTeamPost[]>([]);
  const [postsLoading, setPostsLoading] = useState(false);
  const [postsError, setPostsError] = useState('');

  // チームの情報（読めたら投稿を読む）
  useEffect(() => {
    if (!valid) return;
    const ctrl = new AbortController();
    setLoading(true);
    setError('');
    setTeam(null);
    setPosts([]);
    setPostsError('');
    auroraApi
      .team(node, token, ctrl.signal)
      .then((t) => {
        if (ctrl.signal.aborted) return;
        setTeam(t);
        setLoading(false);
        setPostsLoading(true);
        return auroraApi
          .teamPosts(node, token, ctrl.signal)
          .then((ps) => {
            if (!ctrl.signal.aborted) setPosts(ps);
          })
          .catch((err) => {
            if (axios.isCancel(err) || ctrl.signal.aborted) return;
            setPostsError(isCoreMissing(err) ? NOT_IN_USE_TEXT : auroraTeamErrorText(err));
          })
          .finally(() => {
            if (!ctrl.signal.aborted) setPostsLoading(false);
          });
      })
      .catch((err) => {
        if (axios.isCancel(err) || ctrl.signal.aborted) return;
        setError(isCoreMissing(err) ? NOT_IN_USE_TEXT : auroraTeamErrorText(err));
        setLoading(false);
      });
    return () => ctrl.abort();
  }, [node, token, valid]);

  const backTo = fromTeams ? '/teams' : isNodeId(node) ? `/aurora?kind=teams&node=${node}` : '/aurora?kind=teams';
  const backButton = (
    <Button component={RouterLink} to={backTo} startIcon={<ArrowBackIcon />} sx={{ mb: 2 }}>
      {fromTeams ? 'チームの一覧へ' : 'Aurora の一覧へ'}
    </Button>
  );

  if (!valid) {
    return (
      <Container>
        {backButton}
        <Alert severity="warning">見つかりません。</Alert>
      </Container>
    );
  }
  if (loading) {
    return (
      <Container sx={{ display: 'flex', justifyContent: 'center', mt: 4 }}>
        <CircularProgress />
      </Container>
    );
  }
  if (error || !team) {
    return (
      <Container>
        {backButton}
        <Alert severity="error">{error || '見つかりません。'}</Alert>
      </Container>
    );
  }

  const serverName = team.node_name || formatNodeId(team.node_id);
  const members = teamMemberText(team.member_count);
  const created = formatDate(team.created_at);

  return (
    <Container>
      {backButton}
      <Stack direction="row" alignItems="center" spacing={1} sx={{ mb: 1, minWidth: 0 }}>
        <GroupsIcon color="primary" />
        <Typography variant="h4" component="h1" sx={{ wordBreak: 'break-word' }}>
          {team.name}
        </Typography>
      </Stack>

      <Stack direction="row" spacing={2} alignItems="center" useFlexGap flexWrap="wrap" sx={{ mb: 2 }}>
        <Chip icon={<HubIcon />} label={`${serverName} のチーム`} title={formatNodeId(team.node_id)} />
        {members && (
          <Typography variant="subtitle1" color="text.secondary">
            {members}
          </Typography>
        )}
        {created && (
          <Typography variant="subtitle1" color="text.secondary">
            作った日: {created}
          </Typography>
        )}
      </Stack>

      {/* 参加・申請のボタンは出さない（ほかの鯖のチームには、この鯖から参加できない） */}
      <Typography variant="caption" color="text.secondary" component="p" sx={{ mb: 2 }}>
        ほかの鯖のチームには参加できません（この鯖からは読むだけです）。
      </Typography>

      {team.description && (
        <Typography variant="body1" sx={{ mb: 3, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
          {team.description}
        </Typography>
      )}

      <Typography variant="h5" component="h2" sx={{ mt: 3, mb: 2 }}>
        投稿
      </Typography>
      {postsLoading ? (
        <Box sx={{ display: 'flex', justifyContent: 'center', my: 3 }}>
          <CircularProgress size={24} />
        </Box>
      ) : postsError ? (
        <Alert severity="error">{postsError}</Alert>
      ) : posts.length === 0 ? (
        <Typography color="text.secondary">投稿はまだありません。</Typography>
      ) : (
        <Stack spacing={2}>
          {posts.map((p) => (
            <Paper key={p.id} variant="outlined" component="article" sx={{ p: 2 }}>
              <Typography variant="h6" component="h3" sx={{ wordBreak: 'break-word' }}>
                {p.title}
              </Typography>
              <Typography variant="caption" color="text.secondary" component="p" sx={{ mb: 1, wordBreak: 'break-word' }}>
                {p.author_name || '不明'}
                {formatDateTime(p.created_at) && `・${formatDateTime(p.created_at)}`}
              </Typography>
              <Typography variant="body1" sx={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                {p.body}
              </Typography>
            </Paper>
          ))}
        </Stack>
      )}

      <Typography variant="caption" color="text.secondary" component="p" sx={{ mt: 3 }}>
        このチームは Aurora-Link でつながっている別の鯖（{serverName}）のものです。内容はその鯖が管理しています。
        この鯖からは読むだけで、加入・投稿はできません。
      </Typography>
    </Container>
  );
};

export default AuroraTeamPage;
