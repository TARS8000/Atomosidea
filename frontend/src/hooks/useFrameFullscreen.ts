import { useCallback, useEffect, useState } from 'react';

// Safari（iPad など）の接頭辞付きフルスクリーン API
type WebkitDocument = Document & {
  webkitFullscreenElement?: Element | null;
  webkitExitFullscreen?: () => void;
  webkitFullscreenEnabled?: boolean;
};
type WebkitElement = HTMLElement & { webkitRequestFullscreen?: () => void };

const fullscreenElement = () => document.fullscreenElement ?? (document as WebkitDocument).webkitFullscreenElement ?? null;
// iPhone の Safari は video 以外の要素をフルスクリーンにできない。そのときは CSS で画面いっぱいに広げる（疑似フルスクリーン）
const canUseNativeFullscreen = () =>
  Boolean(document.fullscreenEnabled || (document as WebkitDocument).webkitFullscreenEnabled);

/** 疑似フルスクリーンのときに枠へ足す sx（画面いっぱいに固定して、ほかの部品より前に出す）。 */
export const PSEUDO_FULLSCREEN_SX = {
  position: 'fixed',
  inset: 0,
  width: '100%',
  height: '100%',
  maxWidth: 'none',
  aspectRatio: 'auto',
  m: 0,
  borderRadius: 0,
  zIndex: 1300, // MUI のモーダルと同じ高さ（固定ヘッダーより前）
} as const;

/**
 * ゲームの枠（element）のフルスクリーンを切り替える。
 * - フルスクリーン API が使えればそれを使う（Safari の接頭辞付きも見る）。
 * - 使えない端末（iPhone）では疑似フルスクリーン（isPseudoFullscreen）にする。呼ぶ側は PSEUDO_FULLSCREEN_SX を枠に足し、
 *   ページ側のボタンが隠れるので枠の中に終了ボタンを出す。疑似フルスクリーンの間は後ろのページをスクロールさせない。
 * windowSize は画面の大きさ（フルスクリーン中の倍率の計算に使う）。
 */
export function useFrameFullscreen(element: HTMLElement | null) {
  const [isNativeFullscreen, setIsNativeFullscreen] = useState(false);
  const [isPseudoFullscreen, setIsPseudoFullscreen] = useState(false);
  const [windowSize, setWindowSize] = useState({ width: window.innerWidth, height: window.innerHeight });

  useEffect(() => {
    const onChange = () => {
      const fs = fullscreenElement();
      setIsNativeFullscreen(!!fs && fs === element);
      setWindowSize({ width: window.innerWidth, height: window.innerHeight });
    };
    onChange();
    document.addEventListener('fullscreenchange', onChange);
    document.addEventListener('webkitfullscreenchange', onChange);
    window.addEventListener('resize', onChange);
    return () => {
      document.removeEventListener('fullscreenchange', onChange);
      document.removeEventListener('webkitfullscreenchange', onChange);
      window.removeEventListener('resize', onChange);
    };
  }, [element]);

  useEffect(() => {
    if (!isPseudoFullscreen) return;
    const previous = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    setWindowSize({ width: window.innerWidth, height: window.innerHeight });
    return () => {
      document.body.style.overflow = previous;
    };
  }, [isPseudoFullscreen]);

  const toggleFullscreen = useCallback(() => {
    const el = element as WebkitElement | null;
    if (!el) return;
    if (isPseudoFullscreen) {
      setIsPseudoFullscreen(false);
      return;
    }
    if (fullscreenElement()) {
      if (document.exitFullscreen) document.exitFullscreen().catch(() => undefined);
      else (document as WebkitDocument).webkitExitFullscreen?.();
      return;
    }
    if (!canUseNativeFullscreen()) {
      setIsPseudoFullscreen(true);
    } else if (el.requestFullscreen) {
      el.requestFullscreen().catch(() => setIsPseudoFullscreen(true));
    } else if (el.webkitRequestFullscreen) {
      el.webkitRequestFullscreen();
    } else {
      setIsPseudoFullscreen(true);
    }
  }, [element, isPseudoFullscreen]);

  return {
    isFullscreen: isNativeFullscreen || isPseudoFullscreen,
    isPseudoFullscreen,
    toggleFullscreen,
    windowSize,
  };
}
