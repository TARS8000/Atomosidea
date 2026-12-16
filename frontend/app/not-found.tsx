/**
 * ルートは app/[[...slug]] がどの URL も受けるので、ふつうはここに来ない（Next.js がルートの前で弾いたときなど）。
 * 旧 SPA と同じ外枠（layout）に、空の本文を出す。
 */
export default function NotFound() {
  return null;
}
