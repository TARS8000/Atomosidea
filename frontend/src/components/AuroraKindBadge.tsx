import { Box } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';

export type AuroraItemKind = 'video' | 'game' | 'site' | 'music';

const KIND_LABEL: Record<AuroraItemKind, string> = { video: '動画', game: 'ゲーム', site: '静的サイト', music: '音楽' };

/**
 * カードの右上の印。この鯖の一覧（HomePage）と同じ種類のアイコン（動画・ゲーム・静的サイト・音楽）に、
 * 「ほかの鯖」の印（Hub）を並べる。種類を混ぜた一覧でも、何か・どこのものかが一目で分かるように。
 */
const AuroraKindBadge = ({ kind }: { kind: AuroraItemKind }) => {
  const sx = { fontSize: 18, color: 'white' };
  return (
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
        gap: 0.5,
      }}
      title={`Aurora-Link でつながっている鯖の${KIND_LABEL[kind]}`}
    >
      {kind === 'video' ? (
        <VideocamIcon sx={sx} />
      ) : kind === 'game' ? (
        <SportsEsportsIcon sx={sx} />
      ) : kind === 'music' ? (
        <MusicNoteIcon sx={sx} />
      ) : (
        <PublicIcon sx={sx} />
      )}
      <HubIcon sx={sx} />
    </Box>
  );
};

export default AuroraKindBadge;
