import { useQuery } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { Link, useLocation, useNavigate } from 'react-router';
import { ProviderNotices } from '@/components/access/ProviderNotices';
import { ScimNotices } from '@/components/access/ScimProviders';
import { AccessGate } from '@/components/access/AccessGate';
import { ApiProblem } from '@/components/ApiProblem';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { keepsAccess, mayManageAccess, placeText } from '@/lib/access';
import { isAbout, isReplaced, subjectText, type AccessRule } from '@/lib/accessRules';
import { actorText } from '@/lib/changePhase';
import { useServer } from '@/lib/server';
import { accessRulesQuery, apiKeysQuery } from '@/lib/v2/queries';

type RuleRow = AccessRule & { who: string; where: string; own: boolean; /** Why the rule has no effect. */ idle?: string; replaced: boolean };

const rulePath = (r: Pick<AccessRule, 'name'>) => `/access/${encodeURIComponent(r.name)}`;

const columns: TableColumn<RuleRow>[] = [
  {
    key: 'name',
    label: 'Rule',
    sortable: true,
    render: (r) => (
      <div className="flex min-w-[8rem] max-w-[18rem] flex-col">
        <Link to={rulePath(r)} onClick={(e) => e.stopPropagation()} className="truncate font-medium text-foreground hover:underline" title={r.name}>
          {r.name}
        </Link>
        {r.description && (
          <span className="truncate text-xs text-muted-foreground" title={r.description}>
            {r.description}
          </span>
        )}
      </div>
    ),
  },
  {
    key: 'who',
    label: 'Who',
    sortable: true,
    render: (r) => (
      <div className="flex max-w-[18rem] flex-col items-start gap-1">
        <span className="max-w-full truncate" title={`${r.who} (${r.subject.id})`}>
          {r.who}
        </span>
        {r.own && <Pill tone="info">{r.subject.type === 'person' ? 'You' : r.subject.type !== 'apiKey' ? 'Your group' : 'This UI'}</Pill>}
        {r.idle && (
          <Pill tone="warn" title={r.replaced ? 'The rule has no effect, because the identity provider now sends its groups by itself. Make a rule for one of those.' : 'The rule has no effect'}>
            {r.idle}
          </Pill>
        )}
      </div>
    ),
  },
  { key: 'role', label: 'Role', sortable: true, render: (r) => <Pill tone={r.role === 'admin' ? 'warn' : r.role === 'viewer' ? 'neutral' : 'info'}>{r.role}</Pill> },
  {
    key: 'where',
    label: 'Where',
    sortable: true,
    render: (r) => (
      <span className="line-clamp-2 min-w-[10rem] max-w-[24rem] [overflow-wrap:anywhere]" title={r.where}>
        {r.where}
      </span>
    ),
  },
  {
    key: 'updatedAt',
    label: 'Changed',
    sortable: true,
    render: (r) => (
      <div className="max-w-[14rem] text-muted-foreground">
        <div className="whitespace-nowrap" title={new Date(r.updatedAt).toLocaleString()}>
          {new Date(r.updatedAt).toLocaleDateString()}
        </div>
        <div className="truncate text-xs text-muted-foreground" title={r.source === 'settings' ? undefined : actorText(r.updatedBy)}>
          {r.source === 'settings' ? 'In the settings of the server' : actorText(r.updatedBy)}
        </div>
      </div>
    ),
  },
];

function Rules() {
  const navigate = useNavigate();
  const { info, signIn } = useServer();
  const { state } = useLocation() as { state?: { saved?: string; deleted?: string } };
  const { data, error, refetch } = useQuery(accessRulesQuery());
  const { data: keys } = useQuery(apiKeysQuery());
  if (!data) return error ? <ApiProblem error={error} what="the access rules" onRetry={refetch} /> : <Panel flush><Loading what="the access rules" /></Panel>;
  const states = new Map(keys?.items.map((k) => [k.id, k.state]));
  const rows = data.items.map((r): RuleRow => {
    const keyState = r.subject.type === 'apiKey' ? states.get(r.subject.id) : undefined;
    const replaced = isReplaced(r.subject, signIn?.providers);
    return {
      ...r,
      replaced,
      who: subjectText(r.subject),
      where: placeText(r),
      own: isAbout(r.subject, info?.caller),
      idle: replaced ? 'No effect any more' : r.subject.type !== 'group' && r.subject.name === undefined ? 'Not there any more' : keyState === 'revoked' ? 'Revoked' : keyState === 'expired' ? 'Expired' : undefined,
    };
  });
  return (
    <>
      {(state?.saved || state?.deleted) && (
        <p role="status" className="rounded-lg border border-good/30 bg-good/10 px-5 py-2.5 text-13 text-good [overflow-wrap:anywhere]">
          {state.saved ? `Saved ${state.saved}.` : `Deleted ${state.deleted}.`} That counts from now on.
        </p>
      )}
      <ProviderNotices />
      <ScimNotices />
      <p className="text-xs text-muted-foreground">Rules add up, and an API key also keeps the role that it was created with. Keys in the Kubernetes Secret are always admin and have no rules.{signIn && ' People can only do what the rules for them and their groups allow.'}</p>
      {rows.length === 0 ? (
        <Panel flush>
          <State kind="empty" title="No access rules yet">
            Every API key has only the role that it was created with. A rule gives a key another role, in all or some clusters and namespaces.{signIn && ' People who sign in may see nothing until a rule is for them or one of their groups.'}
          </State>
        </Panel>
      ) : (
        <DataTable data={rows} columns={columns} searchPlaceholder="Search access rules..." defaultSort={{ key: 'name', direction: 'asc' }} onRowClick={(r) => navigate(rulePath(r))} />
      )}
    </>
  );
}

export default function AccessRules() {
  const { info } = useServer();
  return (
    <Page
      title="Access rules"
      sentence="Who has which role, and where."
      actions={
        mayManageAccess(info) &&
        keepsAccess(info) && (
          <Button asChild size="sm">
            <Link to="/new-access-rule">
              <Plus /> New rule
            </Link>
          </Button>
        )
      }
    >
      <AccessGate page="access">
        <Rules />
      </AccessGate>
    </Page>
  );
}
