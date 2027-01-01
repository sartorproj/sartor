import { useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/lib/v2/client';
import { useServer } from '@/lib/server';
import { groupLabels, hasSession, providerName, usesScim } from '@/lib/session';
import { errorMessage } from '../detail/usageQueries';
import { Page, Panel } from '../Page';
import { State } from '../State';
import { Button } from '../ui/button';
import { useSignOut } from './useSignOut';

const SHOWN = 20;

/** Somebody signed in, but no access rule is about them. Says what an admin needs to change that. */
export function NoAccess({ caller }: { caller: Schemas['Caller'] }) {
  const client = useQueryClient();
  const signOut = useSignOut();
  const { signIn } = useServer();
  const { subject, noAccess } = caller;
  const groups = groupLabels(caller.groups, caller.groupDetails);
  const provider = providerName(signIn?.providers, subject?.provider);
  const scim = usesScim(signIn?.providers, subject?.provider);
  return (
    <Page title="No access yet">
      <Panel flush>
        <State kind="forbidden" title="You are signed in, but have no access yet">
          <p className="[overflow-wrap:anywhere]">{noAccess?.message ?? 'No access rule is about you.'}</p>
          {scim && noAccess?.code === 'no_groups' && (
            <p className="mt-1">
              If you had access before, the database of Sartor may have been restored from a backup. Then all groups are empty until {provider ?? 'the identity provider'} sends them again. An admin has to start a full sync there.
            </p>
          )}
          <p className="mt-1">A new access rule counts at once. New groups count {scim ? 'once the identity provider has sent them' : 'after you sign in again'}. This is what an admin needs to know:</p>
          <dl className="mt-3 space-y-1 [overflow-wrap:anywhere]">
            {subject && (
              <div>
                <dt className="inline font-medium text-foreground">You: </dt>
                <dd className="inline">
                  {subject.name}
                  {subject.email && ` · ${subject.email}`}
                  {provider && ` · ${provider}`}
                </dd>
              </div>
            )}
            <div>
              <dt className="inline font-medium text-foreground">Your groups: </dt>
              <dd className="inline">
                {groups.slice(0, SHOWN).join(', ') || 'none'}
                {groups.length > SHOWN && ` and ${groups.length - SHOWN} more`}
              </dd>
            </div>
          </dl>
          <div className="mt-4 flex flex-wrap gap-2">
            <Button size="sm" onClick={() => client.invalidateQueries({ queryKey: ['v2'] })}>
              Check again
            </Button>
            {hasSession(caller) && (
              <Button variant="outline" size="sm" disabled={signOut.isPending || signOut.isSuccess} onClick={() => signOut.mutate()}>
                Sign out
              </Button>
            )}
          </div>
          {signOut.error && (
            <p role="alert" className="mt-2 text-bad">
              You are still signed in: {errorMessage(signOut.error)}
            </p>
          )}
        </State>
      </Panel>
    </Page>
  );
}
