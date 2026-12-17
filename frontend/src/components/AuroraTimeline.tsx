import { Box } from '@mui/material';
import { CARD_GRID_SX } from './cardGrid';
import { AuroraApp, AuroraVideo } from '../api/aurora';
import AuroraVideoCard from './AuroraVideoCard';
import AuroraAppCard from './AuroraAppCard';

/** ほかの鯖の動画・ゲーム・静的サイトを 1 つに混ぜた一覧の 1 件。 */
export type AuroraTimelineItem = { type: 'video'; item: AuroraVideo } | { type: 'app'; item: AuroraApp };

/** 動画とアプリ（ゲーム・静的サイト）を混ぜて、新しい順に並べる（この鯖のトップページの「すべて」と同じ並び）。 */
export const mergeTimeline = (videos: AuroraVideo[], apps: AuroraApp[]): AuroraTimelineItem[] =>
  [
    ...videos.map((v): AuroraTimelineItem => ({ type: 'video', item: v })),
    ...apps.map((a): AuroraTimelineItem => ({ type: 'app', item: a })),
  ].sort((a, b) => (Date.parse(b.item.created_at) || 0) - (Date.parse(a.item.created_at) || 0));

/**
 * 混ぜた一覧のカードの並び。この鯖のトップページ（HomePage）と同じ CARD_GRID_SX で並べ、
 * 上のこの鯖の一覧と列がそろうようにする。peerName は表示する鯖の名前（呼ぶ側が peerDisplayNames で作る）。
 */
const AuroraTimeline = ({
  items,
  peerName,
}: {
  items: AuroraTimelineItem[];
  peerName: (x: { node_id: string; node_name: string }) => string;
}) => (
  <Box sx={CARD_GRID_SX}>
    {items.map((x) => (
      <Box key={`${x.type === 'video' ? 'video' : x.item.kind}/${x.item.node_id}/${x.item.id}`}>
        {x.type === 'video' ? (
          <AuroraVideoCard video={x.item} peerName={peerName(x.item)} />
        ) : (
          <AuroraAppCard app={x.item} peerName={peerName(x.item)} />
        )}
      </Box>
    ))}
  </Box>
);

export default AuroraTimeline;
