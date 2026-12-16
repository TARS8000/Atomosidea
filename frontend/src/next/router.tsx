'use client';

/**
 * react-router-dom と同じ使い方で、Next.js（App Router）の移動を使うための薄い部品。
 *
 * Vite の SPA から Next.js へ移したとき、各ページ・部品のコードと画面の動きを変えないために置いている。
 * 各ページは今までどおり useNavigate / useParams / useLocation / useSearchParams / Link / Navigate を使い、
 * import 元だけが 'react-router-dom' からこのファイルに替わっている。
 *
 * react-router との違い（このアプリで使っていないもの・挙動が同じになるもの）：
 * - navigate の state・location.state：このアプリはどこからも state を渡していない（受け取る側は undefined を
 *   前提に 'unknown' を使う）。なので常に null を返す。
 * - 相対パス（'..' や 'edit' など）：このアプリは '/' で始まる絶対パスだけを使う。
 * - Link の prefetch：react-router は先読みしない。同じにするため、Next.js の先読みは切る（サーバーへの余計な依頼も出さない）。
 */
import NextLink from 'next/link';
import {
  useParams as useNextParams,
  usePathname,
  useRouter,
  useSearchParams as useNextSearchParams,
} from 'next/navigation';
import { forwardRef, useCallback, useEffect, useMemo, type AnchorHTMLAttributes, type ReactNode } from 'react';

type To = string;

export interface NavigateOptions {
  replace?: boolean;
  state?: unknown;
}

export interface NavigateFunction {
  (to: To, options?: NavigateOptions): void;
  (delta: number): void;
}

/** react-router の useNavigate と同じ形。navigate('/x')・navigate('/x', { replace: true })・navigate(-1)。 */
export const useNavigate = (): NavigateFunction => {
  const router = useRouter();
  return useMemo(
    () =>
      ((to: To | number, options?: NavigateOptions) => {
      if (typeof to === 'number') {
        if (to === -1) router.back();
        else if (to === 1) router.forward();
        else window.history.go(to);
        return;
      }
      // react-router（BrowserRouter、ScrollRestoration なし）は移っても画面の位置を動かさない。同じにする
      if (options?.replace) router.replace(to, { scroll: false });
      else router.push(to, { scroll: false });
    }) as NavigateFunction,
    [router],
  );
};

/** react-router の useParams と同じく、URL の動的な部分を文字列で返す（/videos/[id] → { id }）。 */
export const useParams = <T extends Record<string, string | undefined> = Record<string, string | undefined>>(): T => {
  const params = useNextParams();
  return useMemo(() => {
    const out: Record<string, string | undefined> = {};
    for (const [k, v] of Object.entries(params ?? {})) {
      out[k] = Array.isArray(v) ? v.join('/') : v;
    }
    return out as T;
  }, [params]);
};

export interface Location {
  pathname: string;
  search: string;
  hash: string;
  state: unknown;
  key: string;
}

/** react-router の useLocation と同じ形（pathname・search は '?' 付き・hash は '#' 付き）。 */
export const useLocation = (): Location => {
  const pathname = usePathname() ?? '/';
  const searchParams = useNextSearchParams();
  const qs = searchParams?.toString() ?? '';
  return useMemo(
    () => ({
      pathname,
      search: qs ? `?${qs}` : '',
      hash: typeof window !== 'undefined' ? window.location.hash : '',
      state: null,
      key: `${pathname}?${qs}`,
    }),
    [pathname, qs],
  );
};

type SetSearchParams = (
  next: URLSearchParams | string | Record<string, string> | ((prev: URLSearchParams) => URLSearchParams),
  options?: NavigateOptions,
) => void;

/** react-router の useSearchParams と同じく [URLSearchParams, setSearchParams] を返す。 */
export const useSearchParams = (): [URLSearchParams, SetSearchParams] => {
  const router = useRouter();
  const pathname = usePathname() ?? '/';
  const sp = useNextSearchParams();
  const qs = sp?.toString() ?? '';
  const params = useMemo(() => new URLSearchParams(qs), [qs]);
  const setSearchParams = useCallback<SetSearchParams>(
    (next, options) => {
      const value = typeof next === 'function' ? next(new URLSearchParams(qs)) : next;
      const s = new URLSearchParams(value as URLSearchParams | string | Record<string, string>).toString();
      const url = s ? `${pathname}?${s}` : pathname;
      // react-router の setSearchParams は画面の位置を動かさない
      if (options?.replace) router.replace(url, { scroll: false });
      else router.push(url, { scroll: false });
    },
    [router, pathname, qs],
  );
  return [params, setSearchParams];
};

export interface LinkProps extends Omit<AnchorHTMLAttributes<HTMLAnchorElement>, 'href'> {
  to: To;
  replace?: boolean;
  state?: unknown;
  children?: ReactNode;
}

/** react-router の Link と同じく <a href={to}> を出し、クリックでページを読み直さずに移る。MUI の component={Link} でも使える。 */
export const Link = forwardRef<HTMLAnchorElement, LinkProps>(function Link({ to, replace, state: _state, ...rest }, ref) {
  void _state;
  // scroll={false}：react-router と同じく、移っても画面の位置を動かさない
  return <NextLink ref={ref} href={to} replace={replace} prefetch={false} scroll={false} {...rest} />;
});

/** react-router の <Navigate> と同じく、描いたら移る。 */
export const Navigate = ({ to, replace }: { to: To; replace?: boolean }) => {
  const navigate = useNavigate();
  useEffect(() => {
    navigate(to, { replace });
  }, [navigate, to, replace]);
  return null;
};
