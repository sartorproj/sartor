import { useEffect, useState, type ReactNode } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Navigate, useLocation } from 'react-router';
import { identityOf, isSignedOut, isSignInPath, needsSignIn, signInPath } from '@/lib/session';
import { sessionQuery } from '@/lib/v2/queries';
import { SignInPage } from './SignInPage';

const NOBODY = '';

/**
 * Leads to the page for signing in, and back afterwards. A server without sign-in, or an older one, never
 * gets here. What one person loaded is gone before anything is shown to the next.
 */
export function SignInGate({ children }: { children: ReactNode }) {
  const client = useQueryClient();
  const location = useLocation();
  const { data: session } = useQuery(sessionQuery());
  const identity = session && (identityOf(session.caller) ?? NOBODY);
  const [cached, setCached] = useState(identity);
  if (cached === undefined && identity !== undefined) setCached(identity);
  const changed = cached !== undefined && identity !== undefined && cached !== identity;

  useEffect(() => {
    // Nothing is shown while this is true, so no query is in use.
    if (!changed) return;
    client.removeQueries({ predicate: ({ queryKey }) => queryKey[1] !== 'session' });
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setCached(identity);
  }, [client, changed, identity]);

  useEffect(() => {
    const check = (event: { type: string; action?: { type: string; error?: unknown } }) => {
      if (event.type === 'updated' && event.action?.type === 'error' && isSignedOut(event.action.error)) client.invalidateQueries({ queryKey: sessionQuery().queryKey });
    };
    const ends = [client.getQueryCache().subscribe(check), client.getMutationCache().subscribe(check)];
    return () => ends.forEach((end) => end());
  }, [client]);

  const enabled = !!session?.signIn.enabled;
  useEffect(() => {
    if (!enabled) return;
    // A page that the browser kept can be of somebody who has signed out since.
    const back = (event: PageTransitionEvent) => event.persisted && window.location.reload();
    window.addEventListener('pageshow', back);
    return () => window.removeEventListener('pageshow', back);
  }, [enabled]);

  if (changed) return null;
  if (isSignInPath(location.pathname)) return <SignInPage />;
  if (needsSignIn(session)) return <Navigate to={signInPath(location)} replace />;
  return children;
}
