import { useState } from 'react';
import { useInfiniteQuery } from '@tanstack/react-query';
import { AccessGate } from '@/components/access/AccessGate';
import { ProviderNotices } from '@/components/access/ProviderNotices';
import { ScimNotices, ScimProviders } from '@/components/access/ScimProviders';
import { ApiProblem } from '@/components/ApiProblem';
import { Section } from '@/components/detail/primitives';
import { errorMessage } from '@/components/detail/usageQueries';
import { TextField } from '@/components/FormField';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { useServer } from '@/lib/server';
import { providerName } from '@/lib/session';
import { useSettled } from '@/lib/useSettled';
import { groupsQuery } from '@/lib/v2/queries';

function List() {
  const { signIn } = useServer();
  const [search, setSearch] = useState('');
  const settled = useSettled(search.trim());
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage, isFetchNextPageError } = useInfiniteQuery(groupsQuery(settled));
  const groups = data?.pages.flatMap((p) => p.items) ?? [];
  return (
    <Section title="Groups" description="An access rule for a group counts for everybody in it.">
      <div className="mb-3 max-w-sm">
        <TextField label="Search" value={search} onChange={setSearch} placeholder="Name, or its id at the identity provider" />
      </div>
      {!data ? (
        error ? (
          <ApiProblem error={error} what="the groups" onRetry={refetch} />
        ) : (
          <Loading what="the groups" />
        )
      ) : groups.length === 0 ? (
        <State kind={settled ? 'noMatch' : 'empty'} title={settled ? `No group matches ${settled}` : 'No groups have been sent yet'} />
      ) : (
        <>
          <ul aria-label="Groups">
            {groups.map((g) => (
              <li key={g.id} className="border-t border-border/60 py-3 text-13 first:border-t-0 [overflow-wrap:anywhere]">
                <p className="font-medium">
                  {g.name}
                  {g.adminGroup && (
                    <Pill tone="warn" className="ml-2" title="The settings of the server always give it the role admin">
                      Always admin
                    </Pill>
                  )}
                </p>
                <p className="text-xs text-muted-foreground">
                  {g.members === 1 ? '1 active person' : `${g.members} active people`} · {providerName(signIn?.providers, g.provider)}
                </p>
                <p className="text-xs text-muted-foreground">
                  Id {g.id}
                  {g.externalId && ` · at the identity provider ${g.externalId}`}
                </p>
              </li>
            ))}
          </ul>
          {isFetchNextPageError && (
            <p role="alert" className="text-13 text-bad">
              Could not load more: {errorMessage(error)}
            </p>
          )}
          {hasNextPage && (
            <Button variant="outline" disabled={isFetchingNextPage} onClick={() => fetchNextPage()}>
              {isFetchingNextPage ? 'Loading…' : 'Load more'}
            </Button>
          )}
        </>
      )}
    </Section>
  );
}

export default function Groups() {
  const { signIn } = useServer();
  return (
    <Page title="Groups" sentence="Identity providers that send people and groups, and the groups they have sent.">
      <AccessGate page="groups">
        <ProviderNotices />
        {signIn?.providers.some((p) => p.scim) ? (
          <>
            <ScimNotices onGroups />
            <ScimProviders />
            <List />
          </>
        ) : (
          <Panel flush>
            <State kind="off" title="No identity provider sends its groups to this server" />
          </Panel>
        )}
      </AccessGate>
    </Page>
  );
}
