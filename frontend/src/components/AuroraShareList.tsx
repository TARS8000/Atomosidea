import { ReactNode, useCallback, useEffect, useMemo, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  CircularProgress,
  Link,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import VideocamIcon from '@mui/icons-material/Videocam';
import SportsEsportsIcon from '@mui/icons-material/SportsEsports';
import PublicIcon from '@mui/icons-material/Public';
import MusicNoteIcon from '@mui/icons-material/MusicNote';
import GroupIcon from '@mui/icons-material/Group';
import { Team, teamApi } from '../api/team';
import {
  AURORA_SHARE_HELP,
  AURORA_SHARE_KINDS,
  AURORA_SHARE_KIND_LABEL,
  AuroraShareItem,
  AuroraShareKind,
  auroraShareApi,
  auroraShareErrorText,
} from '../api/auroraShare';

/** 一度に出す件数（多いときは「もっと見る」で増やす） */
const PAGE = 50;

export const AuroraShareKindIcon = ({ kind, fontSize = 'small' }: { kind: AuroraShareKind; fontSize?: 'small' | 'medium' }) =>
  kind === 'video' ? (
    <VideocamIcon fontSize={fontSize} />
  ) : kind === 'game' ? (
    <SportsEsportsIcon fontSize={fontSize} />
  ) : kind === 'music' ? (
    <MusicNoteIcon fontSize={fontSize} />
  ) : (
    <PublicIcon fontSize={fontSize} />
  );

const detailPath = (item: AuroraShareItem): string =>
  item.kind === 'video'
    ? `/videos/${encodeURIComponent(item.id)}`
    : item.kind === 'game'
      ? `/games/${encodeURIComponent(item.id)}`
      : item.kind === 'music'
        ? `/music/${encodeURIComponent(item.id)}`
        : `/static-sites/${encodeURIComponent(item.id)}`;

const keyOf = (item: { kind: AuroraShareKind; id: string }) => `${item.kind}:${item.id}`;

const formatDay = (s: string): string => {
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('ja-JP');
};

interface Props {
  /** true：この鯖の公開作品すべて（管理者）。false：自分の公開作品 */
  all?: boolean;
  /** 並べる種類（省略はすべて） */
  kinds?: AuroraShareKind[];
  /** 種類で絞る・題名で探す欄を出す */
  filters?: boolean;
  /** 作品が 1 件も無いときの言葉 */
  emptyText: string;
  /** 一覧の上の説明（省略は決まりの説明。null で出さない） */
  intro?: ReactNode | null;
  /** 一度に出す件数 */
  pageSize?: number;
  /** 上の項目が OFF：✓ は変えられるが、今は見せていないので薄く出す */
  inactive?: boolean;
}

/** 上の項目が OFF のときの一言（✓ は残り、ON にすると効く） */
const InactiveNote = () => (
  <Typography variant="caption" color="text.secondary" component="p" sx={{ mb: 1 }}>
    上の項目が OFF なので、今はどれもほかの鯖に見せていません。✓ は残り、ON にすると効きます。
  </Typography>
);

/** OFF のときに一覧を薄くする */
const inactiveSx = (inactive: boolean) => (inactive ? { opacity: 0.55 } : {});

/**
 * 公開作品を「ほかの鯖（Aurora-Link）にも見せる」のチェックで一覧管理する（マイページ・Aurora-Link の管理画面）。
 * チェックを変えるとその場で保存する（先に見た目を変え、失敗したら戻して誤りを出す）。
 * この鯖で Aurora-Link が動いているかは呼び出し側で確かめる。
 */
const AuroraShareList = ({ all = false, kinds, filters = false, emptyText, intro, pageSize = PAGE, inactive = false }: Props) => {
  const [allItems, setItems] = useState<AuroraShareItem[] | null>(null);
  const [loadError, setLoadError] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState<Set<string>>(new Set());
  const [kind, setKind] = useState<AuroraShareKind | ''>('');
  const [query, setQuery] = useState('');
  const [limit, setLimit] = useState(pageSize);
  const kindKey = (kinds ?? AURORA_SHARE_KINDS).join(',');
  const kindList = useMemo(() => kindKey.split(',') as AuroraShareKind[], [kindKey]);
  const items = useMemo(() => (allItems ? allItems.filter((it) => kindList.includes(it.kind)) : null), [allItems, kindList]);

  const load = useCallback(async () => {
    setLoadError('');
    try {
      setItems(await auroraShareApi.list(all));
    } catch (err) {
      console.error('Failed to load aurora-share list:', err);
      setLoadError('作品の一覧を読み込めませんでした。');
    }
  }, [all]);

  useEffect(() => {
    load();
  }, [load]);

  const shown = useMemo(() => {
    if (!items) return [];
    const q = query.trim().toLowerCase();
    return items.filter((it) => (!kind || it.kind === kind) && (!q || it.title.toLowerCase().includes(q)));
  }, [items, kind, query]);

  const sharedCount = useMemo(() => (items ?? []).filter((it) => it.aurora_share).length, [items]);

  const toggle = async (item: AuroraShareItem, next: boolean) => {
    const k = keyOf(item);
    const apply = (v: boolean) =>
      setItems((prev) => (prev ? prev.map((x) => (keyOf(x) === k ? { ...x, aurora_share: v } : x)) : prev));
    apply(next);
    setBusy((prev) => new Set(prev).add(k));
    setError('');
    try {
      apply(await auroraShareApi.set(item.kind, item.id, next));
    } catch (err) {
      console.error('Failed to update aurora_share:', err);
      apply(!next);
      setError(`「${item.title}」：${auroraShareErrorText(err)}`);
    } finally {
      setBusy((prev) => {
        const s = new Set(prev);
        s.delete(k);
        return s;
      });
    }
  };

  if (loadError) {
    return (
      <Alert
        severity="error"
        action={
          <Button color="inherit" size="small" onClick={load}>
            再読み込み
          </Button>
        }
      >
        {loadError}
      </Alert>
    );
  }
  if (!items) {
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', py: 3 }}>
        <CircularProgress size={24} />
      </Box>
    );
  }

  return (
    <Box>
      {intro === undefined ? (
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          チェックを入れた作品は、{AURORA_SHARE_HELP}全体公開の作品だけが並びます（チーム限定・リンク限定の作品はほかの鯖に見せられません）。
        </Typography>
      ) : (
        intro
      )}

      {filters && items.length > pageSize && (
        <Stack spacing={1.5} sx={{ mb: 2 }}>
          {kindList.length > 1 && (
            <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap">
              <Chip label="すべて" size="small" color={kind === '' ? 'primary' : 'default'} onClick={() => { setKind(''); setLimit(pageSize); }} />
              {kindList.map((k) => (
                <Chip
                  key={k}
                  size="small"
                  icon={<AuroraShareKindIcon kind={k} />}
                  label={AURORA_SHARE_KIND_LABEL[k]}
                  color={kind === k ? 'primary' : 'default'}
                  onClick={() => { setKind(k); setLimit(pageSize); }}
                />
              ))}
            </Stack>
          )}
          <TextField
            size="small"
            label="題名で探す"
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setLimit(pageSize);
            }}
            sx={{ maxWidth: { sm: 360 } }}
            fullWidth
          />
        </Stack>
      )}

      {items.length > 0 && (
        <Typography variant="caption" color="text.secondary" component="p" sx={{ mb: 1 }}>
          見せている作品 {sharedCount} / 公開作品 {items.length} 件
          {(kind || query.trim()) && `（絞り込み ${shown.length} 件）`}
        </Typography>
      )}

      {error && (
        <Alert severity="error" sx={{ mb: 2 }} onClose={() => setError('')}>
          {error}
        </Alert>
      )}

      {inactive && items.length > 0 && <InactiveNote />}

      {items.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          {emptyText}
        </Typography>
      ) : shown.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          条件に合う作品はありません。
        </Typography>
      ) : (
        <Box sx={{ borderTop: 1, borderColor: 'divider', ...inactiveSx(inactive) }}>
          {shown.slice(0, limit).map((item) => {
            const k = keyOf(item);
            const saving = busy.has(k);
            return (
              <Stack
                key={k}
                direction="row"
                alignItems="center"
                spacing={1.5}
                sx={{ py: 1, pr: 1, borderBottom: 1, borderColor: 'divider', minWidth: 0 }}
              >
                <Checkbox
                  checked={item.aurora_share}
                  disabled={saving}
                  onChange={(e) => toggle(item, e.target.checked)}
                  inputProps={{ 'aria-label': `「${item.title}」をほかの鯖に見せる` }}
                />
                <Box
                  sx={{
                    width: 64,
                    flexShrink: 0,
                    aspectRatio: '16 / 9',
                    borderRadius: 1,
                    overflow: 'hidden',
                    bgcolor: 'grey.200',
                    color: 'text.secondary',
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'center',
                  }}
                >
                  {item.thumbnail_url ? (
                    <img
                      src={item.thumbnail_url}
                      alt=""
                      loading="lazy"
                      style={{
                        width: '100%',
                        height: '100%',
                        objectFit: item.kind === 'game' || item.kind === 'music' ? 'contain' : 'cover',
                        display: 'block',
                      }}
                    />
                  ) : (
                    <AuroraShareKindIcon kind={item.kind} />
                  )}
                </Box>
                <Box sx={{ minWidth: 0, flexGrow: 1 }}>
                  <Link
                    component={RouterLink}
                    to={detailPath(item)}
                    underline="hover"
                    color="inherit"
                    variant="body1"
                    noWrap
                    sx={{ display: 'block' }}
                    title={item.title}
                  >
                    {item.title}
                  </Link>
                  <Stack direction="row" alignItems="center" spacing={0.5} sx={{ color: 'text.secondary' }}>
                    <AuroraShareKindIcon kind={item.kind} fontSize="small" />
                    <Typography variant="caption" color="text.secondary" noWrap>
                      {AURORA_SHARE_KIND_LABEL[item.kind]}
                      {formatDay(item.created_at) && ` ・ ${formatDay(item.created_at)}`}
                    </Typography>
                  </Stack>
                </Box>
                {saving && <CircularProgress size={16} sx={{ flexShrink: 0 }} />}
              </Stack>
            );
          })}
        </Box>
      )}

      {shown.length > limit && (
        <Box sx={{ mt: 2, textAlign: 'center' }}>
          <Button onClick={() => setLimit((n) => n + pageSize)}>もっと見る（残り {shown.length - limit} 件）</Button>
        </Box>
      )}
    </Box>
  );
};

export default AuroraShareList;

/**
 * 公開チームを「ほかの鯖（Aurora-Link）にも見せる」のチェックで管理する（Aurora-Link の管理画面。サイトの管理者向け）。
 * チェックを変えるとその場で PATCH /api/teams/<token> {aurora_share} を送る（失敗したら戻す）。
 */
export const AuroraShareTeamList = ({ pageSize = PAGE, inactive = false }: { pageSize?: number; inactive?: boolean }) => {
  const [teams, setTeams] = useState<Team[] | null>(null);
  const [loadError, setLoadError] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState('');
  const [limit, setLimit] = useState(pageSize);

  const load = useCallback(async () => {
    setLoadError('');
    try {
      const res = await teamApi.listPublic();
      setTeams((Array.isArray(res.data) ? res.data : []).filter((t) => t.is_public));
    } catch (err) {
      console.error('Failed to load teams:', err);
      setLoadError('チームの一覧を読み込めませんでした。');
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const shown = useMemo(() => {
    const q = query.trim().toLowerCase();
    return (teams ?? []).filter((t) => !q || t.name.toLowerCase().includes(q));
  }, [teams, query]);
  const sharedCount = useMemo(() => (teams ?? []).filter((t) => t.aurora_share).length, [teams]);

  const toggle = async (team: Team, next: boolean) => {
    const apply = (v: boolean) =>
      setTeams((prev) => (prev ? prev.map((t) => (t.token === team.token ? { ...t, aurora_share: v } : t)) : prev));
    apply(next);
    setBusy((prev) => new Set(prev).add(team.token));
    setError('');
    try {
      await auroraShareApi.setTeam(team.token, next);
    } catch (err) {
      console.error('Failed to update team aurora_share:', err);
      apply(!next);
      setError(`「${team.name}」：${auroraShareErrorText(err)}`);
    } finally {
      setBusy((prev) => {
        const s = new Set(prev);
        s.delete(team.token);
        return s;
      });
    }
  };

  if (loadError) {
    return (
      <Alert
        severity="error"
        action={
          <Button color="inherit" size="small" onClick={load}>
            再読み込み
          </Button>
        }
      >
        {loadError}
      </Alert>
    );
  }
  if (!teams) {
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', py: 3 }}>
        <CircularProgress size={24} />
      </Box>
    );
  }
  if (teams.length === 0) {
    return (
      <Typography variant="body2" color="text.secondary">
        公開チームはまだありません。
      </Typography>
    );
  }

  return (
    <Box>
      {teams.length > pageSize && (
        <TextField
          size="small"
          label="チーム名で探す"
          value={query}
          onChange={(e) => {
            setQuery(e.target.value);
            setLimit(pageSize);
          }}
          sx={{ mb: 1.5, maxWidth: { sm: 360 } }}
          fullWidth
        />
      )}
      <Typography variant="caption" color="text.secondary" component="p" sx={{ mb: 1 }}>
        見せているチーム {sharedCount} / 公開チーム {teams.length} 件
        {query.trim() && `（絞り込み ${shown.length} 件）`}
      </Typography>
      {error && (
        <Alert severity="error" sx={{ mb: 2 }} onClose={() => setError('')}>
          {error}
        </Alert>
      )}
      {inactive && <InactiveNote />}
      {shown.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          条件に合うチームはありません。
        </Typography>
      ) : (
        <Box sx={{ borderTop: 1, borderColor: 'divider', ...inactiveSx(inactive) }}>
          {shown.slice(0, limit).map((team) => {
            const saving = busy.has(team.token);
            return (
              <Stack
                key={team.token}
                direction="row"
                alignItems="center"
                spacing={1.5}
                sx={{ py: 1, pr: 1, borderBottom: 1, borderColor: 'divider', minWidth: 0 }}
              >
                <Checkbox
                  checked={!!team.aurora_share}
                  disabled={saving}
                  onChange={(e) => toggle(team, e.target.checked)}
                  inputProps={{ 'aria-label': `「${team.name}」をほかの鯖に見せる` }}
                />
                <GroupIcon fontSize="small" sx={{ color: 'text.secondary', flexShrink: 0 }} />
                <Box sx={{ minWidth: 0, flexGrow: 1 }}>
                  <Link
                    component={RouterLink}
                    to={`/teams/${encodeURIComponent(team.token)}`}
                    underline="hover"
                    color="inherit"
                    variant="body1"
                    noWrap
                    sx={{ display: 'block' }}
                    title={team.name}
                  >
                    {team.name}
                  </Link>
                  {team.description && (
                    <Typography variant="caption" color="text.secondary" noWrap component="p">
                      {team.description}
                    </Typography>
                  )}
                </Box>
                {saving && <CircularProgress size={16} sx={{ flexShrink: 0 }} />}
              </Stack>
            );
          })}
        </Box>
      )}
      {shown.length > limit && (
        <Box sx={{ mt: 2, textAlign: 'center' }}>
          <Button onClick={() => setLimit((n) => n + pageSize)}>もっと見る（残り {shown.length - limit} 件）</Button>
        </Box>
      )}
    </Box>
  );
};
