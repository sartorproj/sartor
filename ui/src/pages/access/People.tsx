import { useState } from 'react';
import { useInfiniteQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import { AccessGate } from '@/components/access/AccessGate';
import { ApiProblem } from '@/components/ApiProblem';
import { Section } from '@/components/detail/primitives';
import { errorMessage } from '@/components/detail/usageQueries';
import { TextField } from '@/components/FormField';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { useServer } from '@/lib/server';
import { groupLabels, providerName, usesScim } from '@/lib/session';
import { useSettled } from '@/lib/useSettled';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { sessionQuery, usersQuery } from '@/lib/v2/queries';

type User = Schemas['User'];

const GROUPS = 5;
const count = (n: number, what: string) => `${n} ${what}${n === 1 ? '' : 's'}`;

function Person({ user: u }: { user: User }) {
  const client = useQueryClient();
  const { info, signIn } = useServer();
  const [asking, setAsking] = useState(false);
  const own = info?.caller.subject?.type === 'person' && info.caller.subject.id === u.id;
  const end = useMutation({
    mutationFn: () => apiV2.endUserSessions(u.id),
    onSuccess: () => setAsking(false),
    onSettled: () => {
      client.invalidateQueries({ queryKey: ['v2', 'users'] });
      if (own) client.invalidateQueries({ queryKey: sessionQuery().queryKey });
    },
  });
  const scim = usesScim(signIn?.providers, u.provider);
  const groups = groupLabels(u.groups, u.groupDetails);
  const disabled = u.active === false;
  const active = u.sessions + u.personalTokens > 0;
  return (
    <li className="flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-border/60 py-3 text-13 first:border-t-0">
      <div className="min-w-0 flex-1 basis-64 [overflow-wrap:anywhere]">
        <p className="font-medium">
          {u.name}
          {own && <span className="font-normal text-muted-foreground"> (you)</span>}
          {disabled && (
            <Pill tone="warn" className="ml-2" title="The identity provider has disabled them, so they can do nothing here">
              Disabled
            </Pill>
          )}
          {scim && !u.scim && (
            <Pill tone="warn" className="ml-2" title="Only people whom the identity provider has sent can sign in">
              Can't sign in
            </Pill>
          )}
        </p>
        <p className="text-xs text-muted-foreground">{[u.email, u.userName !== u.email && u.userName, providerName(signIn?.providers, u.provider)].filter(Boolean).join(' · ')}</p>
        <p className="text-xs text-muted-foreground" title={groups.slice(0, 200).join(', ')}>
          {groups.length > 0 ? `Groups: ${groups.slice(0, GROUPS).join(', ')}${groups.length > GROUPS ? ` and ${groups.length - GROUPS} more` : ''}` : 'No groups'}
        </p>
        <p className="text-xs text-muted-foreground">
          {u.lastSignInAt ? `last signed in ${new Date(u.lastSignInAt).toLocaleString()}` : 'never signed in'} · {count(u.sessions, 'session')} · {count(u.personalTokens, 'personal token')}
        </p>
        {end.error && (
          <p role="alert" className="text-xs text-bad">
            Could not end them: {errorMessage(end.error)}
          </p>
        )}
      </div>
      {asking ? (
        <div className="space-y-2">
          <p className="max-w-64 text-xs text-muted-foreground">
            {own ? 'You are signed out everywhere, also here,' : 'They are signed out everywhere,'} and the personal tokens stop for good. {own ? 'You can sign in again.' : disabled || (scim && !u.scim) ? "They can't sign in again for now." : 'They can sign in again.'}
          </p>
          <div className="flex flex-wrap gap-2">
            <Button variant="destructive" size="sm" disabled={end.isPending} onClick={() => end.mutate()}>
              {end.isPending ? 'Ending…' : 'End them'}
            </Button>
            <Button variant="ghost" size="sm" onClick={() => setAsking(false)}>
              Cancel
            </Button>
          </div>
        </div>
      ) : (
        active && (
          <Button variant="outline" size="sm" aria-label={`End sessions of ${u.name}`} onClick={() => setAsking(true)}>
            End sessions
          </Button>
        )
      )}
    </li>
  );
}

function List() {
  const { signIn } = useServer();
  const sent = !!signIn?.providers.some((p) => p.scim);
  const [search, setSearch] = useState('');
  const settled = useSettled(search.trim());
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage, isFetchNextPageError } = useInfiniteQuery(usersQuery(settled));
  const people = data?.pages.flatMap((p) => p.items) ?? [];
  return (
    <Section title="People" description={sent ? 'Everybody who has signed in at least once, or whom an identity provider has sent.' : 'Everybody who has signed in at least once.'}>
      <div className="mb-3 max-w-sm">
        <TextField label="Search" value={search} onChange={setSearch} placeholder="Name, user name or email" />
      </div>
      {!data ? (
        error ? (
          <ApiProblem error={error} what="the people" onRetry={refetch} />
        ) : (
          <Loading what="the people" />
        )
      ) : people.length === 0 ? (
        <State kind={settled ? 'noMatch' : 'empty'} title={settled ? `Nobody matches ${settled}` : sent ? 'Nobody is here yet' : 'Nobody has signed in yet'} />
      ) : (
        <>
          <ul aria-label="People">
            {people.map((u) => (
              <Person key={u.id} user={u} />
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

export default function People() {
  const { signIn } = useServer();
  return (
    <Page title="People" sentence="Everybody who has signed in, or whom an identity provider has sent.">
      <AccessGate page="people">
        {signIn ? (
          <List />
        ) : (
          <Panel flush>
            <State kind="off" title="Nobody can sign in to this server" />
          </Panel>
        )}
      </AccessGate>
    </Page>
  );
}
