import { lazy, Suspense } from 'react';
import { Navigate, useLocation, useRoutes, type RouteObject } from 'react-router';
import { PageBoundary } from '@/components/PageBoundary';
import { Loading } from '@/components/State';
import NotFound from '@/pages/NotFound';
import { AREAS } from '.';
import type { LoadPage } from './types';

function Redirect({ to }: { to: string }) {
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: to, search, hash }} replace />;
}

function route(path: string, load: LoadPage): RouteObject {
  const LazyPage = lazy(load);
  return { path, element: <LazyPage /> };
}

// Made once: a page that is made again while it is shown would lose its state.
const ROUTES: RouteObject[] = [
  ...AREAS.flatMap((area) => [
    ...Object.entries(area.routes).map(([path, load]) => route(path, load)),
    ...Object.entries(area.redirects ?? {}).map(([path, to]) => ({ path, element: <Redirect to={to} /> })),
  ]),
  { path: '*', element: <NotFound /> },
];

/** The page at the address. */
export function Pages() {
  const { pathname } = useLocation();
  const page = useRoutes(ROUTES);
  return (
    <PageBoundary at={pathname}>
      <Suspense fallback={<Loading what="the page" />}>{page}</Suspense>
    </PageBoundary>
  );
}
