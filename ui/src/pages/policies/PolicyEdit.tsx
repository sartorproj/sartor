import { useQuery } from '@tanstack/react-query';
import { Link, useParams } from 'react-router';
import { ApiProblem, NeedsDatabase } from '@/components/ApiProblem';
import { Page } from '@/components/Page';
import { PolicyForm } from '@/components/policies/PolicyForm';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { keepsPolicies, mayChangePolicy, mayWritePolicies } from '@/lib/access';
import { useServer } from '@/lib/server';
import { policyQuery } from '@/lib/v2/queries';

function ReadOnly({ to, page }: { to: string; page: string }) {
  return (
    <State
      kind="forbidden"
      title="Policies can't be changed here"
      action={
        <Button asChild variant="outline">
          <Link to={to}>{page}</Link>
        </Button>
      }
    >
      You may only read them. An admin can, and the API does it too.
    </State>
  );
}

export function NewPolicy() {
  const { info } = useServer();
  return (
    <Page title="New policy" sentence="Choose workloads, and what Sartor may do for them. Nothing is saved before you have seen what changes." crumbs={[{ label: 'Policies', to: '/policies' }]}>
      {info && !keepsPolicies(info) ? <NeedsDatabase what="policies" /> : mayWritePolicies(info) ? <PolicyForm /> : <ReadOnly to="/policies" page="See the policies" />}
    </Page>
  );
}

export function EditPolicy() {
  const { policy: name = '' } = useParams();
  const { info } = useServer();
  // The form starts from what is there now, not from what this browser saw some time ago. After that nothing takes the
  // form away: saving says when somebody else changed or deleted the policy.
  const { data: policy, error, refetch, isFetchedAfterMount } = useQuery({ ...policyQuery(name), staleTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false });
  const path = `/policies/${encodeURIComponent(name)}`;
  return (
    <Page title={`Edit ${name}`} sentence="Nothing is saved before you have seen what changes." crumbs={[{ label: 'Policies', to: '/policies' }, { label: name, to: path }]}>
      {error ? (
        <ApiProblem error={error} what="the policy" missing={`There is no policy ${name}`} onRetry={refetch} />
      ) : !policy || !isFetchedAfterMount ? (
        <Loading what="the policy" />
      ) : mayChangePolicy(info, policy) ? (
        <PolicyForm key={policy.name} policy={policy} />
      ) : (
        <ReadOnly to={path} page="See the policy" />
      )}
    </Page>
  );
}
