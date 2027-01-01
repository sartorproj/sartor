import { useQuery } from '@tanstack/react-query';
import { AlertTriangle } from 'lucide-react';
import { Link } from 'react-router';
import { mayManageAccess } from '@/lib/access';
import { useServer } from '@/lib/server';
import type { Schemas } from '@/lib/v2/client';
import { scimProvidersQuery } from '@/lib/v2/queries';
import { ApiProblem } from '../ApiProblem';
import { CopyButton } from '../CopyButton';
import { Section } from '../detail/primitives';
import { Loading } from '../State';

type Provider = Schemas['ScimProvider'];

function useScimProviders() {
  const { info, signIn } = useServer();
  const enabled = mayManageAccess(info) && !!signIn?.providers.some((p) => p.scim);
  const { data, error, refetch } = useQuery({ ...scimProvidersQuery(), enabled });
  // What was loaded before stays in the cache.
  return { data: enabled ? data : undefined, error, refetch };
}

const RESTORE_DOCS = 'https://github.com/sartorproj/sartor/blob/main/docs/sign-in.md#after-a-restore';

/** Never says that everything has arrived: the server only knows whether anybody is in a group. */
function SendAgain({ provider: p, onGroups }: { provider: Provider; onGroups: boolean }) {
  return (
    <div role="status" className="flex items-start gap-2 rounded-lg border border-warn/30 bg-warn/10 px-5 py-3 text-13 text-warn">
      <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
      <div className="min-w-0 space-y-2 [overflow-wrap:anywhere]">
        <p>
          <span className="font-medium">{p.name} has to send everything again.</span> The database was restored from a backup on {new Date(p.syncNeededSince!).toLocaleString()}, and nobody is in a group of {p.name} since. Whoever has rights only from these groups has none until then.
        </p>
        <p>
          Start a full sync at {p.name}, not only one of what changed.{' '}
          <a href={RESTORE_DOCS} target="_blank" rel="noopener noreferrer" className="underline underline-offset-2">
            How to do that
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        </p>
        <p>
          This note goes away as soon as one person is in a group, so others can still be missing then. Compare the number of people in each group{' '}
          {onGroups ? (
            'below'
          ) : (
            <Link to="/groups" className="underline underline-offset-2">
              on the page Groups
            </Link>
          )}{' '}
          with {p.name}.
        </p>
      </div>
    </div>
  );
}

/** Warnings about SCIM providers that need an admin's attention. Nothing when there are none. */
export function ScimNotices({ onGroups = false }: { /** Whether it is the page Groups, and not the one of the access rules. */ onGroups?: boolean }) {
  const { data } = useScimProviders();
  if (!data) return null;
  return (
    <>
      {data.items.filter((p) => p.syncNeededSince).map((p) => <SendAgain key={`${p.id}-sync`} provider={p} onGroups={onGroups} />)}
      {data.items.map(
        (p) =>
          p.groupRulesWithoutEffect > 0 && (
            <div key={`${p.id}-rules`} role="status" className="flex items-start gap-2 rounded-lg border border-warn/30 bg-warn/10 px-5 py-3 text-13 text-warn">
              <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
              <p className="min-w-0 [overflow-wrap:anywhere]">
                {p.groupRulesWithoutEffect === 1 ? '1 access rule' : `${p.groupRulesWithoutEffect} access rules`} for groups of {p.name} {p.groupRulesWithoutEffect === 1 ? 'has' : 'have'} no effect, because {p.name} now sends its groups by itself. Replace {p.groupRulesWithoutEffect === 1 ? 'it' : 'them'} with rules for the groups it sends.
                {onGroups && (
                  <>
                    {' '}
                    <Link to="/access" className="font-medium underline">
                      Open access rules
                    </Link>
                  </>
                )}
              </p>
            </div>
          ),
      )}
    </>
  );
}

const count = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;

/** The identity providers that send people and groups by themselves, and where they have to send them. */
export function ScimProviders() {
  const { data, error, refetch } = useScimProviders();
  return (
    <Section title="Identity providers" description="They send people and groups to this server, and tell it when somebody leaves.">
      {!data ? (
        error ? (
          <ApiProblem error={error} what="the identity providers" onRetry={refetch} />
        ) : (
          <Loading what="the identity providers" rows={2} />
        )
      ) : (
        <ul aria-label="Identity providers">
          {data.items.map((p) => (
            <li key={p.id} className="space-y-1 border-t border-border/60 py-3 text-13 first:border-t-0 first:pt-0 last:pb-0 [overflow-wrap:anywhere]">
              <p className="font-medium">{p.name}</p>
              <p className="text-xs text-muted-foreground">
                {count(p.users, 'person', 'people')} · {count(p.groups, 'group', 'groups')} · {p.lastRequestAt ? `last request ${new Date(p.lastRequestAt).toLocaleString()}` : 'has never sent anything'}
              </p>
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                <span className="min-w-0">
                  Address to enter there: <code className="text-foreground">{p.baseUrl}</code>
                </span>
                <CopyButton text={p.baseUrl} what={`the address for ${p.name}`} />
              </div>
            </li>
          ))}
        </ul>
      )}
    </Section>
  );
}
