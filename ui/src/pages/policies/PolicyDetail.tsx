import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Check, Pencil, Trash2 } from 'lucide-react';
import { Link, useLocation, useNavigate, useParams } from 'react-router';
import { ApiCalls } from '@/components/ApiCall';
import { ApiProblem } from '@/components/ApiProblem';
import { errorMessage } from '@/components/detail/usageQueries';
import { Facts, Page, Panel } from '@/components/Page';
import { SettingRow } from '@/components/SettingRow';
import { Loading } from '@/components/State';
import { Overruled } from '@/components/policies/Overruled';
import { PolicyPreview } from '@/components/policies/PolicyPreview';
import { Button } from '@/components/ui/button';
import { mayChangePolicy, mayWritePolicies } from '@/lib/access';
import { actorText } from '@/lib/changePhase';
import { pluralCount } from '@/lib/format';
import { inputOf, modeText, policyValues, selectorText, type Policy } from '@/lib/policies';
import { useServer } from '@/lib/server';
import { settingLabel, settingValue } from '@/lib/sizing';
import { apiV2 } from '@/lib/v2/api';
import { etagOf, isMissing, isOutdated } from '@/lib/v2/client';
import { policiesQuery, policyPresetsQuery, policyQuery } from '@/lib/v2/queries';

const factsOf = (rows: Array<{ name: string; value: unknown; fromPreset: boolean }>) =>
  rows.map((r) => ({ label: settingLabel(r.name), value: settingValue(r.name, r.value), note: r.fromPreset ? 'from the preset' : undefined }));

/** Asks before the policy is deleted, with what that changes. */
function DeletePolicy({ policy, onCancel }: { policy: Policy; onCancel: () => void }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const preview = useQuery({ queryKey: ['v2', 'policy-deletion', policy.name, policy.revision], queryFn: () => apiV2.previewPolicy(policy.name), gcTime: 0, retry: false });
  const remove = useMutation({
    mutationFn: () => apiV2.deletePolicy(policy.name, policy),
    onSuccess: () => {
      for (const key of ['policies', 'effective-settings']) client.invalidateQueries({ queryKey: ['v2', key] });
      navigate('/policies');
    },
  });
  const outdated = remove.error && isOutdated(remove.error);
  return (
    <Panel title={`Delete ${policy.name}?`} note="It can't be brought back." className="border-bad">
      <div className="space-y-3">
        {preview.data ? <PolicyPreview preview={preview.data} deleting /> : !preview.error && <p role="status" className="text-muted-foreground">Loading which workloads change…</p>}
        {preview.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            Could not load which workloads change, so it can&apos;t be deleted: {errorMessage(preview.error)}
          </p>
        )}
        {remove.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            {isMissing(remove.error) ? 'Somebody else deleted it already.' : outdated ? 'Somebody changed the policy after you opened it, so it was not deleted.' : `Could not delete the policy: ${errorMessage(remove.error)}`}
          </p>
        )}
        <div className="flex flex-wrap gap-2">
          {outdated ? (
            <Button
              variant="outline"
              onClick={() => {
                client.invalidateQueries({ queryKey: ['v2', 'policy', policy.name] });
                onCancel();
              }}
            >
              Show it as it is now
            </Button>
          ) : (
            <Button variant="destructive" disabled={!preview.data || remove.isPending} onClick={() => remove.mutate()}>
              {remove.isPending ? 'Deleting…' : 'Delete policy'}
            </Button>
          )}
          <Button variant="ghost" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </div>
    </Panel>
  );
}

function Rows({ title, rows }: { title: string; rows: string[] }) {
  return (
    <SettingRow name={title}>
      <ul className="grid gap-1 text-sm text-foreground">
        {rows.map((row, i) => (
          <li key={i}>{row[0].toUpperCase() + row.slice(1)}</li>
        ))}
      </ul>
    </SettingRow>
  );
}

function sentenceOf(policy: Policy): string {
  if (!policy.enabled) return 'Turned off, so it changes nothing.';
  const what = policy.mode === 'write' ? 'Makes changes' : policy.mode === 'recommend' ? 'Only recommends' : 'Leaves changes to other policies';
  if (policy.matching === undefined) return `${what}.`;
  return policy.matching === 0 ? 'No workload matches, so it changes nothing.' : `${what}, for ${pluralCount(policy.matching, 'workload')}.`;
}

const when = (time: string) => new Date(time).toLocaleString();

export default function PolicyDetail() {
  const { policy: name = '' } = useParams();
  const { info } = useServer();
  const location = useLocation();
  const navigate = useNavigate();
  const { data: policy, error, refetch } = useQuery({ ...policyQuery(name), refetchInterval: 60_000 });
  const { data: presets } = useQuery(policyPresetsQuery());
  const { data: policies } = useQuery(policiesQuery());
  const state = (location.state ?? {}) as { saved?: boolean; deleting?: boolean };
  const crumbs = [{ label: 'Policies', to: '/policies' }];

  if (!policy || isMissing(error)) {
    return (
      <Page title={name} crumbs={crumbs}>
        {error ? <ApiProblem error={error} what="the policy" missing={`There is no policy ${name}`} onRetry={refetch} /> : <Loading what="the policy" />}
      </Page>
    );
  }

  const values = policyValues(policy, presets?.items ?? []);
  const hidden = [policy.scope.otherClusters && 'clusters', policy.scope.otherNamespaces && 'namespaces'].filter(Boolean).join(' and ');
  const mayChange = mayChangePolicy(info, policy);
  const path = `/policies/${encodeURIComponent(policy.name)}`;
  const setDeleting = (deleting: boolean) => navigate(location.pathname, { replace: true, state: { deleting } });
  return (
    <Page
      title={policy.name}
      crumbs={crumbs}
      sentence={sentenceOf(policy)}
      actions={
        mayChange && (
          <>
            <Button asChild variant="outline" size="sm">
              <Link to={`${path}/edit`}>
                <Pencil /> Edit
              </Link>
            </Button>
            <Button variant="outline" size="sm" disabled={state.deleting} onClick={() => setDeleting(true)}>
              <Trash2 /> Delete
            </Button>
          </>
        )
      }
    >
      {state.saved && (
        <p role="status" className="flex items-start gap-2 rounded-lg border border-good px-4 py-3">
          <Check aria-hidden className="mt-0.5 size-4 shrink-0 text-good" />
          Saved. The workloads get the new settings with their next analysis, which starts within a few minutes.
        </p>
      )}
      {state.deleting && mayChange && <DeletePolicy key={policy.revision} policy={policy} onCancel={() => setDeleting(false)} />}
      <Overruled policy={policy} others={policies?.items ?? []} />
      <Facts
        facts={[
          { label: 'Priority', value: policy.priority },
          { label: 'Changes', value: modeText(policy.mode) },
          ...(policy.preset ? [{ label: 'Preset', value: policy.preset }] : []),
          { label: 'Last change', value: <span title={`Created by ${actorText(policy.createdBy)} on ${when(policy.createdAt)}`}>{when(policy.updatedAt)}</span>, note: `by ${actorText(policy.updatedBy)}` },
        ]}
      />
      {policy.description && <p className="max-w-[75ch] text-muted-foreground [overflow-wrap:anywhere]">{policy.description}</p>}
      <Panel title="Workloads" note={policy.matching !== undefined && pluralCount(policy.matching, 'workload')} flush>
        <ul>
          <Rows title="Applies to" rows={policy.scope.include?.map(selectorText) ?? ['Every workload']} />
          {policy.scope.exclude && <Rows title="Except" rows={policy.scope.exclude.map(selectorText)} />}
        </ul>
        {(hidden || (mayWritePolicies(info) && !mayChange)) && (
          <p className="border-t border-border px-4 py-2 text-13 text-muted-foreground">
            The policy {hidden ? `also names ${hidden}` : 'can also apply to clusters'} that you may not see.{mayWritePolicies(info) && ' Only an admin of all its clusters can change it.'}
          </p>
        )}
      </Panel>
      <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-2">
        <Panel title="Guardrails" flush>
          <Facts layout="rows" facts={factsOf(values.guardrails)} />
          <p className="border-t border-border px-4 py-2 text-13 text-muted-foreground">{values.guardrails.length > 0 ? 'They apply with those of all other matching policies. The strictest wins.' : 'This policy has no guardrails.'}</p>
        </Panel>
        <Panel title="Settings" flush>
          <Facts layout="rows" facts={factsOf(values.settings)} />
          <p className="border-t border-border px-4 py-2 text-13 text-muted-foreground">{values.settings.length > 0 ? 'They apply where no higher priority, override or Tailoring sets them.' : 'Nothing besides the guardrails.'}</p>
        </Panel>
      </div>
      {!mayWritePolicies(info) && !hidden && (
        <ApiCalls
          title="Change or delete this policy"
          role="admin"
          calls={[
            { title: 'Shows which workloads get other settings, without saving anything:', request: { method: 'POST', path: '/policies:preview', body: { name: policy.name, policy: inputOf(policy) } } },
            { title: 'Replaces the policy, unless somebody changed it since this page was loaded:', request: { method: 'PUT', path, etag: etagOf(policy), body: inputOf(policy) } },
            { title: 'Deletes the policy:', request: { method: 'DELETE', path, etag: etagOf(policy) } },
          ]}
        />
      )}
    </Page>
  );
}
