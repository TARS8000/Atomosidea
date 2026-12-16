/**
 * どのルートにも当たらない URL。旧 SPA（react-router）はヘッダーと空の本文を出していたので、同じく本文は空にする
 * （外枠とヘッダーは layout が出す）。HTTP の状態は 404 になる。
 */
export default function NotFound() {
  return null;
}
