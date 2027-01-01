import { hasFeature, offReason, type Feature } from '@/lib/features';
import { useServer } from '@/lib/server';
import { State } from './State';

/** Whether the server has a feature, and what to say instead of the page when it doesn't. */
// eslint-disable-next-line react-refresh/only-export-components
export function useFeature(feature: Feature): boolean {
  return hasFeature(useServer().info, feature);
}

/** Why a page has nothing to show on this server. */
export function FeatureState({ feature, what }: { feature: Feature; /** "Alerts" */ what: string }) {
  const { info } = useServer();
  const reason = offReason(info, feature);
  if (!reason) {
    return (
      <State kind="outdated" title={`${what} need a newer Sartor server`}>
        This server has version {info?.version ?? 'unknown'}. Update it to the release of this UI. All other pages work as before.
      </State>
    );
  }
  return (
    <State kind="off" title={`${what} are off`}>
      {/[.!?]$/.test(reason) ? reason : `${reason}.`}
      {info?.database === 'none' && (
        <>
          {' '}
          Set <code className="rounded bg-muted px-1 font-mono text-xs">SARTOR_DATABASE_URL</code> for the server.
        </>
      )}
    </State>
  );
}
