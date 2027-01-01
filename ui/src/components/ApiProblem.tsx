import { isMissing, isProblem, isUnavailable } from '@/lib/v2/client';
import { ErrorNote } from './AnalyticsNotes';
import { State } from './State';

/** Why a page has nothing to show, and what helps. */
export function ApiProblem({ error, what, missing, onRetry }: { error: unknown; /** "the policies" */ what: string; /** Said when it isn't there. */ missing?: string; onRetry?: () => void }) {
  if (isProblem(error, 'database_required')) return <NeedsDatabase what={what} />;
  if (isUnavailable(error)) {
    return (
      <State kind="outdated" title="This Sartor server is too old for this page">
        It can&apos;t show {what} yet. Update the server to the release of this UI.
      </State>
    );
  }
  if (missing && isMissing(error)) {
    return (
      <State kind="empty" title={missing}>
        It was removed, or you may not see it.
      </State>
    );
  }
  return <ErrorNote error={error} what={what} onRetry={onRetry} />;
}

export function NeedsDatabase({ what }: { what: string }) {
  return (
    <State kind="off" title="This needs a database">
      The server keeps {what} in PostgreSQL, and it has none. With Helm, <code className="rounded bg-muted px-1 font-mono text-foreground">mode=all-in-one</code> brings one. Else set{' '}
      <code className="rounded bg-muted px-1 font-mono text-foreground">SARTOR_DATABASE_URL</code> for the server.
    </State>
  );
}
