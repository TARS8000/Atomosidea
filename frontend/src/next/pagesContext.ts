'use client';

import { createContext, type ComponentType } from 'react';
import type { PageName } from './pageNames';

/**
 * Shell が RoutePage にページの表を渡すための context。
 * RoutePage はサーバーでも評価されるので、ページのコードを import する Shell.tsx とは別のファイルに置く
 * （RoutePage → Shell と import すると、ページ全部がサーバーで評価されてしまう）。
 */
export const PagesContext = createContext<Record<PageName, ComponentType> | null>(null);
