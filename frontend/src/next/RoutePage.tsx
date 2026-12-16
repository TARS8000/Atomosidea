'use client';

import { useContext } from 'react';
import { PagesContext } from './pagesContext';
import type { PageName } from './pageNames';

/**
 * app/ 以下の page.tsx が描く小さな部品。Shell が渡す表から、名前のページを描く。
 * Shell の中（ブラウザ）でだけ描かれるので、ページのコードはサーバーでは動かない。
 */
export default function RoutePage({ name }: { name: PageName }) {
  const pages = useContext(PagesContext);
  if (!pages) return null;
  const Page = pages[name];
  return <Page />;
}
