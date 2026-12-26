import { Box } from '@mui/material';
import { CARD_GRID_SX } from './cardGrid';
import { AuroraApp, AuroraMusic, AuroraVideo } from '../api/aurora';
import AuroraVideoCard from './AuroraVideoCard';
import AuroraAppCard from './AuroraAppCard';
import AuroraMusicCard from './AuroraMusicCard';

/** ほかの鯖の動画・ゲーム・静的サイト・音楽を 1 つに混ぜた一覧の 1 件。 */
export type AuroraTimelineItem =
  | { type: 'video'; item: AuroraVideo }
  | { type: 'app'; item: AuroraApp }
  | { type: 'music'; item: AuroraMusic };

/** 動画とアプリ（ゲーム・静的サイト）と音楽を混ぜて、新しい順に並べる（この鯖のトップページの「すべて」と同じ並び）。 */
export const mergeTimeline = (videos: AuroraVideo[], apps: AuroraApp[], music: AuroraMusic[] = []): AuroraTimelineItem[] =>
  [
    ...videos.map((v): AuroraTimelineItem => ({ type: 'video', item: v })),
    ...apps.map((a): AuroraTimelineItem => ({ type: 'app', item: a })),
    ...music.map((m): AuroraTimelineItem => ({ type: 'music', item: m })),
  ].sort((a, b) => (Date.parse(b.item.created_at) || 0) - (Date.parse(a.item.created_at) || 0));

const itemKey = (x: AuroraTimelineItem): string =>
  `${x.type === 'app' ? x.item.kind : x.type}/${x.item.node_id}/${x.item.id}`;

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
      <Box key={itemKey(x)}>
        {x.type === 'video' ? (
          <AuroraVideoCard video={x.item} peerName={peerName(x.item)} />
        ) : x.type === 'music' ? (
          <AuroraMusicCard music={x.item} peerName={peerName(x.item)} />
        ) : (
          <AuroraAppCard app={x.item} peerName={peerName(x.item)} />
        )}
      </Box>
    ))}
  </Box>
);

export default AuroraTimeline;
