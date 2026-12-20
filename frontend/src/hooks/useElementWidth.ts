import { useEffect, useState } from 'react';

/**
 * 要素の表示幅（px）を返し、サイズが変わるたびに更新する。
 * 要素がまだ無いときは fallback を返す。
 * ゲーム枠のように「800x450 の座標で作った中身を、画面幅に合わせて縮める」ときに使う。
 */
export function useElementWidth(element: HTMLElement | null, fallback: number): number {
  const [width, setWidth] = useState(fallback);

  useEffect(() => {
    if (!element) return;
    const update = () => setWidth(element.clientWidth || fallback);
    update();
    // ResizeObserver が無い古いブラウザでは、ウィンドウのリサイズで代用する
    if (typeof ResizeObserver === 'undefined') {
      window.addEventListener('resize', update);
      return () => window.removeEventListener('resize', update);
    }
    const observer = new ResizeObserver(update);
    observer.observe(element);
    return () => observer.disconnect();
  }, [element, fallback]);

  return width;
}
