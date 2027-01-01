import { useQuery } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { Link, useNavigate } from 'react-router';
import { ApiCalls } from '@/components/ApiCall';
import { ApiProblem, NeedsDatabase } from '@/components/ApiProblem';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { Page, Panel } from '@/components/Page';
import { Pill } from '@/components/ops';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Urgent } from '@/components/Urgent';
import { keepsPolicies, limitText, mayWritePolicies } from '@/lib/access';
import type { ApiRequest } from '@/lib/apiCall';
import { DASH, formatCount, pluralCount } from '@/lib/format';
import { guardrailConflicts, modeText, policyValues, scopeText, type GuardrailConflict, type Policy } from '@/lib/policies';
import { policyPath } from '@/lib/paths';
import { useServer } from '@/lib/server';
import { settingLabel } from '@/lib/sizing';
import { policiesQuery, policyPresetsQuery } from '@/lib/v2/queries';

const EXAMPLE: ApiRequest = {
  method: 'PUT',
  create: true,
  path: '/policies/keep-it-safe',
  body: { priority: 100, mode: 'recommend', scope: { include: [{ namespaces: ['shop', 'team-*'] }] }, guardrails: { minMemory: '64Mi', maxChangePercent: 50 } },
};

const CONFLICTS_SHOWN = 5;

function Conflicts({ conflicts }: { conflicts: GuardrailConflict[] }) {
  const [first, ...more] = conflicts;
  if (!first) return null;
  const name = (p: Policy) => (
    <Link to={policyPath(p.name)} className="font-medium text-foreground underline underline-offset-2">
      {p.name}
    </Link>
  );
  const text = (c: GuardrailConflict) => (
    <>
      {name(c.low)} wants at least {c.min} {c.resource}, {name(c.high)} at most {c.max}. A workload that both match gets no change.
    </>
  );
  return (
    <Urgent
      tone="warn"
      title="Guardrails that contradict each other"
      action={
        <Button asChild>
          <Link to={policyPath(first.low.name)}>Open {first.low.name}</Link>
        </Button>
      }
    >
      <p>{text(first)}</p>
      {more.length > 0 && (
        <details className="mt-1">
          <summary className="w-fit cursor-pointer select-none py-1 hover:text-foreground">And {formatCount(more.length)} more</summary>
          <ul className="grid gap-1">
            {more.slice(0, CONFLICTS_SHOWN).map((c) => (
              <li key={`${c.low.name} ${c.high.name} ${c.resource}`}>{text(c)}</li>
            ))}
            {more.length > CONFLICTS_SHOWN && <li>And {formatCount(more.length - CONFLICTS_SHOWN)} others.</li>}
          </ul>
        </details>
      )}
    </Urgent>
  );
}

type PolicyRow = Policy & { appliesTo: string; sets: string[] };

const right = 'text-right [&>div]:justify-end';

const columns: TableColumn<PolicyRow>[] = [
  {
    key: 'name',
    label: 'Policy',
    sortable: true,
    render: (p) => (
      <div className="flex min-w-0 max-w-48 flex-col sm:max-w-72">
        <span className="flex min-w-0 items-center gap-2">
          <Link to={policyPath(p.name)} onClick={(e) => e.stopPropagation()} className="truncate font-medium text-foreground hover:underline" title={p.name}>
            {p.name}
          </Link>
          {!p.enabled && <Pill>Off</Pill>}
        </span>
        <span className="line-clamp-2 text-xs text-muted-foreground [overflow-wrap:anywhere]" title={p.description}>
          {p.description || p.sets.join(', ') || 'Sets nothing'}
        </span>
      </div>
    ),
  },
  {
    key: 'appliesTo',
    label: 'Applies to',
    className: 'max-md:hidden',
    render: (p) => (
      <span className="line-clamp-2 min-w-48 max-w-96 [overflow-wrap:anywhere]" title={p.appliesTo}>
        {p.appliesTo}
      </span>
    ),
  },
  {
    key: 'matching',
    label: 'Workloads',
    sortable: true,
    className: `${right} max-sm:hidden`,
    render: (p) => (
      <span className="font-mono tabular-nums" title={p.enabled ? undefined : 'How many it would apply to if it was enabled'}>
        {p.matching === undefined ? DASH : p.matching === 0 ? <span className="font-sans text-warn">None</span> : formatCount(p.matching)}
      </span>
    ),
  },
  { key: 'mode', label: 'Changes', sortable: true, render: (p) => <span className={p.mode ? 'sm:whitespace-nowrap' : 'text-muted-foreground sm:whitespace-nowrap'}>{modeText(p.mode)}</span> },
  { key: 'priority', label: 'Priority', sortable: true, className: `${right} max-sm:hidden`, render: (p) => <span className="font-mono tabular-nums">{p.priority}</span> },
];

export default function Policies() {
  const navigate = useNavigate();
  const { info } = useServer();
  const noDatabase = !!info && !keepsPolicies(info);
  const { data, error, refetch } = useQuery({ ...policiesQuery(), enabled: !noDatabase });
  const { data: presets } = useQuery({ ...policyPresetsQuery(), enabled: !noDatabase });
  const limit = limitText(info);
  const mayWrite = mayWritePolicies(info);

  const conflicts = data ? guardrailConflicts(data.items, presets?.items ?? []) : [];
  const offCount = data ? data.items.filter((p) => !p.enabled).length : 0;
  const sentence = noDatabase
    ? 'Policies need a database.'
    : !data
      ? undefined
      : data.items.length === 0
        ? 'No policies yet.'
        : [
            `${formatCount(data.items.length)} ${data.items.length === 1 ? 'policy' : 'policies'}`,
            offCount > 0 && `${offCount} off`,
            conflicts.length > 0 && pluralCount(conflicts.length, 'guardrail conflict'),
          ]
            .filter(Boolean)
            .join(', ') + (data.items.length > 1 ? '. Where several match, the highest priority wins.' : '.');

  let body;
  if (noDatabase) body = <NeedsDatabase what="policies" />;
  else if (!data) body = error ? <ApiProblem error={error} what="the policies" onRetry={refetch} /> : <Loading what="the policies" />;
  else {
    const rows = data.items.map((p): PolicyRow => {
      const values = policyValues(p, presets?.items ?? []);
      return { ...p, appliesTo: scopeText(p.scope), sets: [...values.guardrails, ...values.settings].map((v) => settingLabel(v.name)) };
    });
    body = (
      <>
        {limit && <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">You may only see {limit}, so only policies that can apply there are listed.</p>}
        <Conflicts conflicts={conflicts} />
        {rows.length === 0 ? (
          <Panel>
            <State
              kind="empty"
              className="p-0"
              title="No policies yet"
              action={
                mayWrite ? (
                  <Button asChild>
                    <Link to="/new-policy">Create the first policy</Link>
                  </Button>
                ) : (
                  <Button asChild variant="outline">
                    <Link to="/discovery">See what Sartor found</Link>
                  </Button>
                )
              }
            >
              A policy says which workloads Sartor follows, whether and how it changes them, and within which limits.{!mayWrite && ' An admin creates it.'}
            </State>
          </Panel>
        ) : (
          <DataTable data={rows} columns={columns} searchPlaceholder="Search policies..." defaultSort={{ key: 'priority', direction: 'desc' }} searchable={rows.length > 5} onRowClick={(p) => navigate(policyPath(p.name))} />
        )}
        {!mayWrite && <ApiCalls title="Create a policy" role="admin" calls={[{ title: 'Creates the policy keep-it-safe:', request: EXAMPLE }]} />}
      </>
    );
  }

  return (
    <Page
      title="Policies"
      sentence={sentence}
      actions={
        data &&
        data.items.length > 0 &&
        mayWrite && (
          <Button asChild variant={conflicts.length > 0 ? 'outline' : 'default'}>
            <Link to="/new-policy">
              <Plus /> New policy
            </Link>
          </Button>
        )
      }
    >
      {body}
    </Page>
  );
}
