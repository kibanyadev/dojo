import { lazy } from 'react';

/** The terminal chunk, fetched on first render (R41); the page wraps it in Suspense. */
export const LazyTerminal = lazy(() => import('./Terminal'));
