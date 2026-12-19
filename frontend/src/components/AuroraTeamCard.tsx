import { Link as RouterLink } from 'react-router-dom';
import { Box, Card, CardContent, Chip, Stack, Typography } from '@mui/material';
import GroupsIcon from '@mui/icons-material/Groups';
import HubIcon from '@mui/icons-material/Hub';
import { AuroraTeam } from '../api/aurora';

/** メンバーの数の表示（0 は分からないことがあるので出さない）。 */
export const teamMemberText = (n: number): string => (n > 0 ? `メンバー ${n.toLocaleString('ja-JP')} 人` : '');

/**
 * Aurora-Link でつながっている鯖の公開チーム 1 件のカード（/aurora の一覧とトップページで使う。Docs/AuroraLink.md 4.15.6）。
 * 名前・説明・メンバーの数・鯖の名前を文字としてだけ出す。開くのはこの鯖の /aurora/<node>/teams/<token>。
 * peerName は表示する鯖の名前（呼ぶ側が peerDisplayNames で作る）。
 */
const AuroraTeamCard = ({ team, peerName }: { team: AuroraTeam; peerName: string }) => {
  const members = teamMemberText(team.member_count);
  return (
    <Card
      component={RouterLink}
      to={`/aurora/${team.node_id}/teams/${team.token}`}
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
      <CardContent sx={{ flexGrow: 1 }}>
        <Stack direction="row" alignItems="center" spacing={1} sx={{ mb: 1, minWidth: 0, pr: 4 }}>
          <GroupsIcon color="action" />
          <Typography variant="h6" component="div" noWrap title={team.name}>
            {team.name}
          </Typography>
        </Stack>
        {team.description && (
          <Typography
            variant="body2"
            color="text.secondary"
            sx={{
              mb: 1,
              whiteSpace: 'pre-wrap',
              wordBreak: 'break-word',
              display: '-webkit-box',
              WebkitLineClamp: 3,
              WebkitBoxOrient: 'vertical',
              overflow: 'hidden',
            }}
          >
            {team.description}
          </Typography>
        )}
        <Stack direction="row" spacing={0.5} useFlexGap flexWrap="wrap" sx={{ mb: 0.5 }}>
          <Chip size="small" icon={<GroupsIcon />} label="チーム" />
          <Chip size="small" color="secondary" variant="outlined" icon={<HubIcon />} label="ほかの鯖" />
        </Stack>
        <Stack direction="row" alignItems="center" spacing={0.5} sx={{ minWidth: 0 }}>
          <HubIcon sx={{ fontSize: 16, color: 'text.secondary' }} />
          <Typography variant="body2" color="text.secondary" noWrap>
            {peerName}
          </Typography>
        </Stack>
        {members && (
          <Typography variant="caption" color="text.secondary">
            {members}
          </Typography>
        )}
      </CardContent>
      {/* 右上に「ほかの鯖」の印を出す（AuroraAppCard と同じ） */}
      <Box
        sx={{
          position: 'absolute',
          top: 8,
          right: 8,
          backgroundColor: 'rgba(100, 100, 100, 0.7)',
          borderRadius: 1,
          p: '2px 4px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'center',
        }}
        title="Aurora-Link でつながっている鯖のチーム"
      >
        <HubIcon sx={{ fontSize: 18, color: 'white' }} />
      </Box>
    </Card>
  );
};

export default AuroraTeamCard;
