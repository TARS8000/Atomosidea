import { useEffect, useState } from 'react';
import axios from 'axios';
import { Chip } from '@mui/material';

/**
 * 管理者の名前の横に出す「管理者」の札（Docs/AuroraLoginIdServer.md 1.6 の D-2）。
 * ID 鯖の人は「@ID鯖」を付けずに名前が出るので、管理者と同じ名前・似た名前を名乗っても札で見分けられるようにする。
 * 管理者の ID は GET /api/auth/admins（ログイン不要）を 1 回だけ読む。古い auth-service（口が無い）なら札は出さない。
 */
let cached: Promise<Set<string>> | null = null;

export const fetchAdminIds = (): Promise<Set<string>> => {
  if (!cached) {
    cached = axios
      .get<{ ids: string[] }>('/api/auth/admins')
      .then((r) => new Set((r.data.ids || []).map((id) => id.toLowerCase())))
      .catch(() => new Set<string>());
  }
  return cached;
};

export const useAdminIds = (): Set<string> => {
  const [ids, setIds] = useState<Set<string>>(new Set());
  useEffect(() => {
    let alive = true;
    fetchAdminIds().then((s) => alive && setIds(s));
    return () => {
      alive = false;
    };
  }, []);
  return ids;
};

/** userId が管理者なら「管理者」の札を出す（文の中に置けるよう span で描く）。 */
const AdminBadge = ({ userId }: { userId?: string | number | null }) => {
  const ids = useAdminIds();
  if (userId === undefined || userId === null || !ids.has(String(userId).toLowerCase())) return null;
  return (
    <Chip
      component="span"
      size="small"
      color="primary"
      variant="outlined"
      label="管理者"
      sx={{ ml: 0.75, height: 20, fontSize: '0.7rem', verticalAlign: 'middle', '& .MuiChip-label': { px: 0.75 } }}
    />
  );
};

export default AdminBadge;
