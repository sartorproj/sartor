import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { isApprover, isOther, keepsApprovals, lateDecision, ownReason, requestedByText, rulesThatChanged, type Approval } from '@/lib/approval';
import { exactValues } from '@/lib/exactValues';
import { differences, unknownFields } from '@/lib/approvalContent';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { accessRule, cluster, granted, serverInfo } from '@/lib/v2/testFixtures';
import { NewAccessRule } from '@/pages/access/AccessRuleEdit';
import AccessRules from '@/pages/access/AccessRules';
import Groups from '@/pages/access/Groups';
import People from '@/pages/access/People';
import PersonalTokens, { NewToken } from '@/pages/access/PersonalTokens';
import { ProviderNotices } from './access/ProviderNotices';
import { ApprovalPanel } from './changes/ApprovalPanel';
import { ServerGate } from './ServerGate';
import { personLabels } from '@/lib/accessRules';
import { when } from '@/lib/format';
import { ServerProvider } from './ServerProvider';

const PROVIDERS = [{ id: 'main', name: 'Example ID', type: 'oidc', scim: false }];
const signIn: Schemas['SignIn'] = { enabled: true, providers: PROVIDERS, recovery: false };
const person = (over: Partial<Schemas['Caller']> = {}, ...grants: Schemas['Grant'][]): Schemas['Caller'] => ({
  ...granted(...grants).caller,
  credential: 'session',
  subject: { type: 'person', id: 'usr_1', name: 'Alex Example', email: 'alex@example.com', provider: 'main' },
  groups: ['team-a'],
  ...over,
});
const ADMIN = person({}, { role: 'admin' });

interface Setup {
  caller?: Schemas['Caller'];
  session?: Schemas['Session'] | null;
  data?: Array<[unknown[], unknown]>;
  url?: string;
  error?: Error;
}

function html(node: ReactNode, { caller = ADMIN, session = { signIn, caller }, data = [], url = '/', error }: Setup = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  const fail = (key: string, e: Error) => client.getQueryCache().build(client, { queryKey: ['v2', key] }).setState({ status: 'error', error: e, fetchStatus: 'idle' });
  if (error) fail('server-info', error);
  else client.setQueryData(['v2', 'server-info'], serverInfo({ caller }));
  client.setQueryData(['v2', 'clusters'], { items: [cluster('example-east')] });
  if (session) client.setQueryData(['v2', 'session'], session);
  for (const [key, value] of data) client.setQueryData(['v2', ...key], value);
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <ServerProvider>{node}</ServerProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const text = (node: ReactNode, setup?: Setup) =>
  html(node, setup)
    .replace(/<[^>]+>/g, ' ')
    .replace(/&#x27;/g, "'")
    .replace(/&quot;/g, '"')
    .replace(/\s+/g, ' ');

describe('the gate', () => {
  const page = <p>secret page</p>;

  test('nobody sees a page without signing in', () => {
    expect(text(page, { session: { signIn } })).not.toContain('secret page');
    expect(text(page)).toContain('secret page');
    expect(text(page, { session: { signIn: { enabled: false, providers: [], recovery: false } } })).toContain('secret page');
  });

  test('the page for signing in', () => {
    const at = (url: string, over: Partial<Schemas['SignIn']> = {}) => text(page, { url, session: { signIn: { ...signIn, ...over } } });
    expect(at('/sign-in')).toContain('Sign in with Example ID');
    expect(at('/sign-in')).not.toContain('recovery');
    expect(at('/sign-in', { recovery: true })).toContain('Use the recovery key');
    expect(at('/sign-in?error=denied&provider=main')).toContain('Example ID refused');
    expect(at('/sign-in', { providers: [] })).toContain('no identity provider');
  });

  test.each(['metadata_expired', 'something_new'])('a provider with the problem %s has no link, the others do', (problem) => {
    const providers = [{ id: 'main', name: 'Example ID', type: 'saml', scim: false, problem }, { id: 'other', name: 'Other', type: 'oidc', scim: false }];
    const page = html(<p />, { url: '/sign-in', session: { signIn: { ...signIn, providers } } });
    expect(page).not.toContain('/auth/login/main');
    expect(page).toContain('/auth/login/other');
    expect(page).toMatch(/<button[^>]*aria-describedby="why-not-main"[^>]*disabled=""|<button[^>]*disabled=""[^>]*aria-describedby="why-not-main"/);
    expect(page).toContain('Nobody can sign in with Example ID now');
  });

  test('a certificate that expires is only for admins, and signing in stays possible', () => {
    const providers = [{ id: 'main', name: 'Example ID', type: 'saml', scim: false, problem: 'certificate_expired' }];
    const session = { signIn: { ...signIn, providers } };
    const page = html(<p />, { url: '/sign-in', session });
    expect(page).toContain('/auth/login/main');
    expect(page).not.toContain('certificate');

    const notice = (caller: Schemas['Caller']) => text(<ProviderNotices />, { caller, session: { ...session, caller } });
    expect(notice(ADMIN)).toContain('replace the metadata file');
    expect(notice(person({}, { role: 'viewer' }))).not.toContain('certificate');
  });

  test('a session that ended does not look like a missing API key', () => {
    const gate = <ServerGate>{page}</ServerGate>;
    expect(text(gate, { session: null, error: new ProblemError('Sign in', 401, 'sign_in_required') })).toContain('Loading who is signed in');
    expect(text(gate, { session: null, error: new ProblemError('Two', 400, 'several_credentials') })).toContain('SARTOR_SIGN_IN=true');
    const proxy = text(gate, { session: null, error: new ProblemError('A proxy adds an API key', 403, 'forbidden') });
    for (const part of ['A proxy adds an API key', 'SARTOR_SIGN_IN=true']) expect(proxy).toContain(part);
    expect(proxy).not.toContain("doesn't allow reading");
  });

  test('people who look the same are told apart by their provider, and then by their id', () => {
    const [main, partners] = [{ id: 'main', name: 'Example ID' }, { id: 'partners', name: 'Partner login' }] as Schemas['IdentityProvider'][];
    const sam = (id: string, provider: string) => ({ id, name: 'Sam Lee', email: 'sam@example.com', provider });
    expect(personLabels([sam('usr_1', 'main')], [main])).toEqual(['Sam Lee, sam@example.com']);
    expect(personLabels([sam('usr_1', 'main'), sam('usr_2', 'partners')], [main, partners])).toEqual(['Sam Lee, sam@example.com, Example ID', 'Sam Lee, sam@example.com, Partner login']);
    expect(personLabels([sam('usr_1', 'main'), sam('usr_2', 'main')], [main])).toEqual(['Sam Lee, sam@example.com, usr_1', 'Sam Lee, sam@example.com, usr_2']);
    expect(personLabels([sam('usr_1', 'gone')], [main])).toEqual(['Sam Lee, sam@example.com, gone']);
  });

  test('somebody without a role is told why, and what an admin needs', () => {
    const t = text(<ServerGate>{page}</ServerGate>, { caller: person({ role: 'none', grants: [], noAccess: { code: 'no_matching_rule', message: 'No rule is about you.' } }) });
    for (const part of ['No rule is about you.', 'alex@example.com', 'team-a', 'Example ID']) expect(t).toContain(part);
    expect(t).not.toContain('secret page');
  });

  test('missing group rights after a restore are said above every page, with a link to the groups only for admins', () => {
    const syncNeeded = { syncNeeded: true };
    const gate = <ServerGate>{page}</ServerGate>;
    const viewer = text(gate, { caller: person(syncNeeded, { role: 'viewer' }) });
    expect(viewer).toContain('Rights from groups may be missing until Example ID sends them again after a restore of the database.');
    expect(viewer).toContain('secret page');
    expect(viewer).not.toContain('Show the groups');
    expect(text(gate, { caller: person(syncNeeded, { role: 'admin' }) })).toContain('after a restore of the database. Show the groups');
    expect(text(gate)).not.toContain('Rights from groups may be missing');
  });

  test('the recovery key is always noticed', () => {
    const recovery = { ...ADMIN, credential: 'recovery', subject: { type: 'recovery', name: 'Recovery key' } };
    expect(text(<ServerGate>{page}</ServerGate>, { caller: recovery })).toContain('You use the recovery key');
    expect(text(<PersonalTokens />, { caller: recovery })).toContain("The recovery key can't create any");
  });
});

test('a new token is shown with what it can do', () => {
  const personalToken = { id: 'pat_1', name: 'laptop', access: 'write', createdAt: '2026-01-01T00:00:00Z', expiresAt: '2026-02-01T00:00:00Z' };
  const t = text(<NewToken created={{ token: 'example-token', personalToken }} onDone={() => {}} />);
  expect(t).toContain('example-token');
  expect(t).toContain('shown only once');
});

describe('access rules for people', () => {
  const rules = [
    accessRule('mine', { subject: { type: 'person', id: 'usr_1', name: 'Alex Example' } }),
    accessRule('ours', { subject: { type: 'group', id: 'team-a', provider: 'main' } }),
    accessRule('theirs', { subject: { type: 'group', id: 'team-a', provider: 'other' } }),
  ];
  test('mark those of the caller and their groups, and no group is missing', () => {
    const t = text(<AccessRules />, { data: [[['access-rules'], { items: rules }], [['api-keys'], { items: [] }]] });
    expect(t).toContain('group team-a of main Your group');
    expect(t).not.toContain('group team-a of other Your group');
    expect(t).toContain('person Alex Example You');
    expect(t).not.toContain('Not there any more');
  });

  test('without sign-in, only keys can be chosen', () => {
    const session = { signIn: { enabled: false, providers: [], recovery: false } };
    const data: Setup['data'] = [[['api-keys'], { items: [] }]];
    expect(text(<NewAccessRule />, { data, session, caller: granted({ role: 'admin' }).caller })).not.toContain('Who');
    expect(text(<NewAccessRule />, { data })).toContain('Who');
  });
});

describe('groups that an identity provider sends', () => {
  const scimSession = (caller = ADMIN) => ({ signIn: { ...signIn, providers: [{ id: 'main', name: 'Example ID', type: 'oidc', scim: true }] }, caller });
  const provider = (over: Partial<Schemas['ScimProvider']> = {}): Schemas['ScimProvider'] => ({ id: 'main', name: 'Example ID', baseUrl: 'https://sartor.example.com/scim/v2/main', users: 1, groups: 2, groupRulesWithoutEffect: 0, ...over });
  const group = (id: string, over: Partial<Schemas['Group']> = {}): Schemas['Group'] => ({ id, provider: 'main', name: 'Platform', members: 1, adminGroup: false, createdAt: '2026-01-01T00:00:00Z', ...over });
  const pages = (items: unknown[]) => ({ pages: [{ items }], pageParams: [undefined] });
  const restored: NonNullable<Setup['data']>[number] = [['scim-providers'], { items: [provider({ syncNeededSince: '2026-01-02T00:00:00Z' })] }];

  test('rules for them count, those for groups of the sign-in no longer do', () => {
    const rules = [
      accessRule('sent', { subject: { type: 'scimGroup', id: 'grp_1', provider: 'main', name: 'Platform' } }),
      accessRule('gone', { subject: { type: 'scimGroup', id: 'grp_2', provider: 'main' } }),
      accessRule('before', { subject: { type: 'group', id: 'team-a', provider: 'main' } }),
    ];
    const t = text(<AccessRules />, { session: scimSession(), caller: person({ groups: ['grp_1'] }, { role: 'admin' }), data: [[['access-rules'], { items: rules }], [['api-keys'], { items: [] }]] });
    expect(t).toContain('group Platform of main Your group');
    expect(t).toContain('group grp_2 of main Not there any more');
    expect(t).toContain('group team-a of main No effect any more');
    expect(t).not.toContain('send everything again');
  });

  test('an admin learns that they are empty after a restored backup, and never that all have arrived', () => {
    for (const [page, where] of [[<Groups />, 'in each group below with'], [<AccessRules />, 'in each group on the page Groups with']] as const) {
      const data: Setup['data'] = [restored, [['access-rules'], { items: [] }], [['groups', ''], pages([])]];
      const t = text(page, { session: scimSession(), data });
      for (const part of ['Example ID has to send everything again.', 'Start a full sync at Example ID', 'others can still be missing then', where]) expect(t).toContain(part);
      expect(html(page, { session: scimSession(), data })).toContain('docs/sign-in.md#after-a-restore');
      expect(text(page, { session: scimSession(), data, caller: person({}, { role: 'viewer' }) })).not.toContain('send everything again');
      expect(text(page, { data })).not.toContain('send everything again');
    }
  });

  test('an admin learns about rules without effect', () => {
    const notice: NonNullable<Setup['data']>[number] = [
      ['scim-providers'],
      { items: [provider({ groupRulesWithoutEffect: 2 })] },
    ];
    for (const page of [<Groups />, <AccessRules />]) {
      const data: Setup['data'] = [notice, [['access-rules'], { items: [] }], [['groups', ''], pages([])]];
      const t = text(page, { session: scimSession(), data });
      expect(t).toContain('2 access rules for groups of Example ID have no effect');
      expect(text(page, { session: scimSession(), data, caller: person({}, { role: 'viewer' }) })).not.toContain('have no effect');
    }
    expect(text(<Groups />, { session: scimSession(), data: [notice, [['groups', ''], pages([])]] })).toContain('Open access rules');
  });

  test('the page tells groups with the same name apart', () => {
    const t = text(<Groups />, { session: scimSession(), data: [[['scim-providers'], { items: [provider()] }], [['groups', ''], pages([group('grp_1', { externalId: 'ext-1' }), group('grp_2', { members: 0, adminGroup: true })])]] });
    for (const part of ['has never sent anything', '1 person · 2 groups', 'https://sartor.example.com/scim/v2/main', 'grp_1 · at the identity provider ext-1', '1 active person', '0 active people', 'Always admin']) expect(t).toContain(part);
  });

  test('without any, the page says so and asks for nothing', () => {
    expect(text(<Groups />)).toContain('No identity provider sends its groups');
  });

  test('people have the names of their groups, and it shows who can do nothing', () => {
    const user = { provider: 'main', groups: ['grp_1', 'grp_9'], groupDetails: [{ id: 'grp_1', name: 'Platform' }, { id: 'grp_9' }], sessions: 0, personalTokens: 0, createdAt: '2026-01-01T00:00:00Z', active: true, scim: true };
    const data: Setup['data'] = [
      [['users', ''], pages([{ ...user, id: 'usr_2', name: 'Kim', active: false }, { ...user, id: 'usr_3', name: 'Nora', scim: false, groups: [], groupDetails: [] }])],
    ];
    const t = text(<People />, { session: scimSession(), data });
    expect(t).toMatch(/Kim Disabled .*Groups: Platform, grp_9 never signed in/);
    expect(t).toMatch(/Nora Can't sign in/);
    expect(text(<People />, { data })).not.toContain("Can't sign in");
  });

  test('somebody without a role reads what helps and sees group names', () => {
    const caller = person({ role: 'none', grants: [], groups: ['grp_1', 'grp_9'], groupDetails: [{ id: 'grp_1', name: 'Platform' }, { id: 'grp_9' }], noAccess: { code: 'no_groups', message: 'You are in no group.' } });
    const gate = <ServerGate>page</ServerGate>;
    const scimText = text(gate, { caller, session: scimSession(caller) });
    expect(scimText).toContain('once the identity provider has sent them');
    expect(scimText).toContain('Platform, grp_9');
    expect(scimText).toContain('all groups are empty until Example ID sends them again. An admin has to start a full sync there.');
    expect(text(gate, { caller })).toContain('after you sign in again');
    expect(text(gate, { caller })).not.toContain('full sync');
    const noRule = { ...caller, noAccess: { code: 'no_matching_rule', message: 'No rule.' } };
    expect(text(gate, { caller: noRule, session: scimSession(noRule) })).not.toContain('full sync');
    const syncNeeded = { ...caller, noAccess: { code: 'sync_needed', message: 'The database was restored, so all groups are empty.' } };
    const syncText = text(gate, { caller: syncNeeded, session: scimSession(syncNeeded) });
    expect(syncText).toContain('The database was restored, so all groups are empty.');
    expect(syncText).not.toContain('may have been restored');
  });
});

describe('approvals', () => {
  const approval = (over: Partial<Approval> = {}): Approval => ({
    state: 'pending',
    digest: 'd1',
    applyWith: 'pullRequest',
    repository: 'example/shop',
    path: 'apps/api.yaml',
    requesters: [],
    requesterUnknown: false,
    fileChanges: [],
    hiddenFileChanges: false,
    ruleChanges: [],
    allowSelf: false,
    policies: [{ name: 'careful', updatedAt: '2026-01-01T00:00:00Z', updatedBy: { kind: 'person', name: 'Kim' } }],
    requestedAt: '2026-01-01T00:00:00Z',
    mayDecide: { approve: true, reject: true },
    ...over,
  });
  const change = (over: Partial<Schemas['Change']> = {}): Schemas['Change'] => ({
    id: 'chg_1',
    workload: { cluster: 'example-east', namespace: 'shop', group: 'apps', kind: 'Deployment', name: 'api' },
    phase: 'proposed',
    applyWith: 'pullRequest',
    createdAt: '2026-01-01T00:00:00Z',
    before: [{ name: 'app', requests: { cpu: '1', memory: '1073741825' }, limits: { cpu: '2' } }],
    written: [{ name: 'app', requests: { cpu: '253m', memory: '1000000001' }, limits: { memory: '1500Mi' } }],
    approval: approval(),
    ...over,
  });
  const panel = (c: Schemas['Change'], outdated = false, setup: Setup = {}) => text(<ApprovalPanel change={c} approval={c.approval!} outdated={outdated} onNewest={() => {}} onStale={() => {}} />, setup);

  test('warns before the decision when the requester is unknown', () => {
    expect(panel(change({ approval: approval({ requesterUnknown: true }) }))).toContain("whose person Sartor doesn't know");
    expect(panel(change())).not.toContain("whose person Sartor doesn't know");
  });

  test('show the values as they are sent, and what stays', () => {
    expect(exactValues(change())).toEqual([
      {
        container: 'app',
        values: [
          { what: 'CPU request', before: '1', after: '253m' },
          { what: 'Memory request', before: '1073741825', after: '1000000001' },
          { what: 'CPU limit', before: '2', after: undefined },
          { what: 'Memory limit', before: 'none', after: '1500Mi' },
        ],
      },
    ]);
    const t = panel(change());
    for (const part of ['253m', '1000000001', '1500Mi', 'stays as it is', 'example/shop', 'The default branch', 'apps/api.yaml', 'careful', 'Kim', 'Sartor itself', 'Approve these values']) expect(t).toContain(part);
  });

  test('another way to apply it keeps its name and is no pull request', () => {
    const other = change({ approval: approval({ applyWith: 'somethingNew' as 'pullRequest', repository: undefined, path: undefined }) });
    const t = panel(other);
    expect(t).toContain('Applied with somethingNew');
    for (const part of ['pull request', 'Pull request', 'Repository', 'Branch', 'File', 'Git']) expect(t).not.toContain(part);
    expect(t).toContain('Approve these values');
    expect(panel(change())).toContain('Applied with A pull request');
  });

  test('what is shown stays when the server has something else', () => {
    const shown = change();
    expect(isOther(shown, change({ approval: approval({ digest: 'd2' }) }))).toBe(true);
    expect(isOther(shown, change({ approval: undefined }))).toBe(true);
    expect(isOther(shown, change({ approval: approval({ state: 'approved' }) }))).toBe(false);
    expect(isOther(change({ approval: approval({ state: 'expired' }) }), change({ approval: approval({ digest: 'd2' }) }))).toBe(false);
    expect(isOther(undefined, shown)).toBe(false);
    const inOpenRequest = (a: Partial<Approval>) => change({ id: 'chg_open', approval: approval(a) });
    for (const state of ['approved', 'used', 'rejected'] as const) expect(isOther(shown, inOpenRequest({ state }))).toBe(false);
    expect(isOther(shown, inOpenRequest({ state: 'used', digest: 'd2' }))).toBe(true);
    expect(isOther(shown, inOpenRequest({}))).toBe(true);
    expect(panel(shown, true)).toContain('changed after the page loaded it');
  });

  const alex: Schemas['AuditActor'] = { kind: 'person', id: 'usr_1', name: 'Alex' };
  const kim: Schemas['AuditActor'] = { kind: 'person', id: 'usr_2', name: 'Kim' };
  const at = '2026-01-01T00:00:00Z';

  test('all that is written is shown, with its place in Git', () => {
    const t = panel(
      change({
        approval: approval({
          scalingTargets: [{ kind: 'HorizontalPodAutoscaler', name: 'api', resource: 'cpu', container: 'app', from: [{ averageUtilization: 70 }, { averageUtilization: 75 }], to: { averageValue: '700m' } }],
          verticalPodAutoscalers: [{ name: 'api-vpa', container: 'app', minAllowed: { cpu: '101m', memory: '257Mi' }, maxAllowed: { cpu: '2' } }],
          alignedResources: ['cpu', 'memory'],
          provider: 'gitlab',
          headBranch: 'sartor/api',
          writeBackType: 'flux-helmrelease',
          helmValuePath: 'api.resources',
          containerPaths: { app: 'api.app.resources' },
          flux: { name: 'release', namespace: 'gitops', valuesConfigMap: { name: 'api-values', key: 'v.yaml' } },
          autoscalerFile: { path: 'apps/hpa.yaml', helmValuePath: 'autoscaling.metrics' },
        }),
      }),
    );
    for (const part of [
      'HorizontalPodAutoscaler api, CPU of the container app: 70% of the request or 75% of the request 700m per pod',
      'api-vpa, container app: at least 101m CPU and 257Mi memory , at most 2 CPU',
      'The CPU and memory requests are calculated for a scaling target in percent',
      'Provider GitLab',
      'Written to the branch sartor/api',
      'Kind of file Flux HelmRelease',
      'api.resources',
      'Path for app api.app.resources',
      'gitops/release',
      'api-values, v.yaml',
      'apps/hpa.yaml',
      'autoscaling.metrics',
    ])
      expect(t).toContain(part);
    expect(t).not.toContain("doesn't know what it means");
  });

  test('lists everything that changes in Git, and marks what else changes', () => {
    const path = 'apps/api.yaml';
    const vpa = { path, object: { kind: 'VerticalPodAutoscaler', name: 'api', namespace: 'shop' } };
    const policy = 'spec.resourcePolicy.containerPolicies[containerName=app]';
    const c = change({
      approval: approval({
        verticalPodAutoscalers: [{ name: 'api', container: 'app', minAllowed: { cpu: '101m' } }],
        fileChanges: [
          { path, object: { kind: 'Deployment', name: 'api' }, field: 'spec.template.spec.containers[name=app].resources.requests.cpu', from: '1', to: '253m' },
          { ...vpa, field: `${policy}.minAllowed.cpu`, from: '500m', to: '101m' },
          { ...vpa, field: `${policy}.minAllowed.memory`, from: '2Gi', to: '1000000001' },
          { path: 'apps/other.yaml', document: 2, field: 'debug', from: '', openPullRequest: true },
        ],
      }),
    });
    const t = panel(c);
    for (const part of [
      '3 values in 1 file. Sartor writes nothing else.',
      "2 values also change, but aren't among the calculated ones",
      'Deployment api spec.template',
      'VerticalPodAutoscaler api in shop',
      `${policy}.minAllowed.memory 2Gi 1000000001 Also changes`,
      "Only if it can't, it changes that one instead: apps/other.yaml document 2 debug \"\" removed Also changes",
    ])
      expect(t).toContain(part);
    expect(t).not.toContain('101m Also changes');
    expect(panel(change())).toContain("This request is from a version of the server that didn't list it.");
    expect(panel(c)).not.toContain('Something else changes too');

    const other = { ...c.approval!.fileChanges[0], field: 'x', otherObject: { kind: 'Deployment', name: 'worker', namespace: 'batch' } };
    const shared = change({ approval: approval({ ...c.approval, fileChanges: [...c.approval!.fileChanges, other, { ...other, otherObject: { name: 'jobs' } }] }) });
    expect(panel(shared)).toContain('For Deployment worker in batch');
    expect(panel(shared)).toContain('something other than this workload: Deployment worker in batch; Something jobs.');
    expect(panel(shared)).toContain('for the whole cluster where the file has no namespace');
    expect(differences(c, shared).map((d) => d.what)).toContain('apps/api.yaml, Deployment api, x, for Deployment worker in batch');

    const mayDecide = { approve: false, reject: true, code: 'forbidden' };
    const hidden = change({ approval: approval({ ...c.approval, hiddenFileChanges: true, mayDecide }) });
    const text = panel(hidden);
    expect(text).toContain('Something else changes too, in a namespace that you can');
    expect(text).not.toContain('Sartor writes nothing else');
    expect(text).toContain('You can reject this, but not approve it');
    expect(text).not.toContain('Approve these values');
    expect(text).toContain('Reject');
    expect(differences(c, hidden)).toHaveLength(1);
    expect(panel(change({ approval: approval({ hiddenFileChanges: true, mayDecide }) }))).toContain('Something else changes too');

    const more = { ...c, approval: approval({ ...c.approval, digest: 'd2', fileChanges: [{ ...c.approval!.fileChanges[0], from: '2' }, ...c.approval!.fileChanges.slice(1)] }) };
    expect(differences(c, more)).toEqual([{ what: 'apps/api.yaml, Deployment api, spec.template.spec.containers[name=app].resources.requests.cpu', before: 'replaces 1', after: 'replaces 2' }]);
  });

  test('names what it does not know', () => {
    const target = { kind: 'ScaledObject', name: 'api', resource: 'cpu', from: [{ averageUtilization: 70 }], to: { value: '9' }, window: '5m' };
    const c = change({ approval: approval({ scalingTargets: [target], replicas: { min: 3 } } as unknown as Partial<Approval>) });
    expect(unknownFields(c)).toEqual([
      { field: 'scalingTargets.to.value', value: '"9"' },
      { field: 'scalingTargets.window', value: '"5m"' },
      { field: 'replicas', value: '{"min":3}' },
    ]);
    const t = panel(c);
    for (const part of ["doesn't know what it means", 'replicas: {"min":3}', 'scalingTargets.window: "5m"']) expect(t).toContain(part);
    expect(unknownFields(change({ written: [{ name: 'app', claims: ['gpu'] } as unknown as Schemas['NamedResources']] }))).toEqual([{ field: 'written.claims', value: '["gpu"]' }]);
    expect(panel(change({ approval: approval({ writeBackType: 'jsonnet', provider: 'forge' }) }))).toMatch(/Provider forge.*jsonnet/);
  });

  test('whoever changed a rule behind it is named with it, and is told why they can not approve', () => {
    const mayDecide = { approve: false, reject: true, code: 'own_request' };
    const changed = change({ approval: approval({ requesters: [alex], ruleChanges: [{ policy: 'careful', at, by: alex }], mayDecide }) });
    expect(requestedByText(changed)).toBe('Alex, who changed the policy careful');
    expect(ownReason(changed, 'usr_1')).toBe('You changed the policy careful, which can be the reason for this change, so somebody else has to approve it.');
    const t = panel(changed);
    for (const part of ['You changed the policy careful', 'Can nobody else approve here?', 'Rules that changed careful , changed by Alex', 'Asked for by Alex, who changed the policy careful']) expect(t).toContain(part);
    expect(html(<ApprovalPanel change={changed} approval={changed.approval!} outdated={false} onNewest={() => {}} onStale={() => {}} />)).toContain('docs/policies.md#approvals');

    const several = change({ requestedBy: alex, approval: approval({ requesters: [alex, kim], ruleChanges: [{ at, by: alex }, { policy: 'old', deleted: true, at, by: kim }] }) });
    expect(requestedByText(several)).toBe('Alex; Kim, who deleted the policy old');
    expect(ownReason(several, 'usr_1')).toBe('You asked for this change and changed the override, so somebody else has to approve it.');
    expect(ownReason(several, 'usr_2')).toContain('You deleted the policy old,');
    expect(ownReason(change({ approval: approval({ ruleChanges: [{ at, by: { kind: 'apiKey', name: 'ci' } }] }) }), 'usr_1')).toContain('an API key that you created');
    expect(ownReason(change(), 'usr_1')).toBe('You asked for this change, so somebody else has to approve it.');
  });

  test('a rule that changed several times is one entry, with the newest first', () => {
    const [first, second, third] = ['2026-01-01T10:00:00Z', '2026-01-02T10:00:00Z', '2026-01-03T10:00:00Z'];
    const one = change({ approval: approval({ ruleChanges: [{ policy: 'careful', at: first, by: kim }] }) });
    // The server sends the rules that apply first, and what they replaced after them.
    const again = change({ approval: approval({ ruleChanges: [{ policy: 'careful', at: third, by: alex }, { at: second, by: kim }, { policy: 'careful', at: first, by: kim }] }) });
    expect(rulesThatChanged(again.approval!.ruleChanges)).toEqual([
      { policy: 'careful', deleted: false, newest: `changed by Alex on ${when(third)}`, earlier: `changed by Kim on ${when(first)}` },
      { policy: undefined, deleted: false, newest: `changed by Kim on ${when(second)}`, earlier: '' },
    ]);
    expect(rulesThatChanged([{ policy: 'careful', at: first, by: kim }, { policy: 'careful', deleted: true, at: second, by: kim }])[0].deleted).toBe(true);
    expect(differences(one, again).find((d) => d.what === 'The policy careful')).toMatchObject({ before: `changed by Kim on ${when(first)}`, after: `changed by Alex on ${when(third)}` });
    expect(rulesThatChanged([first, second, third].map((at) => ({ policy: 'careful', at, by: kim })))[0].earlier).toBe(`changed by Kim on ${when(second)} and ${when(first)}`);
  });

  test('says what is different by now', () => {
    const shown = change({ approval: approval({ alignedResources: ['cpu'] }) });
    expect(differences(shown, shown)).toEqual([]);
    const unknown = change({ approval: approval({ alignedResources: ['cpu'], requesterUnknown: true }) });
    expect(isOther(shown, unknown)).toBe(true);
    expect(differences(shown, unknown).map((d) => [d.what, d.after])).toEqual([
      ['Asked for by', "An API key whose person isn't known"],
      ['Asked for with a credential whose person isn\u2019t known', 'yes'],
    ]);
    const values = change({ written: [{ name: 'app', requests: { cpu: '300m', memory: '1000000001' }, limits: { memory: '1500Mi' } }], approval: approval({ digest: 'd2', headBranch: 'other' }) });
    expect(differences(shown, values)).toEqual([
      { what: 'CPU request of app', before: 'from 1 to 253m', after: 'from 1 to 300m' },
      { what: 'Calculated for a target in percent', before: 'CPU', after: 'none' },
      { what: 'Written to the branch', before: 'none', after: 'other' },
    ]);
    expect(differences(shown, change({ approval: undefined }))).toEqual([{ what: 'State', before: 'Waits for an approval', after: 'No approval is needed' }]);
    const t = text(<ApprovalPanel change={shown} approval={shown.approval!} outdated differences={differences(shown, values)} onNewest={() => {}} onStale={() => {}} />);
    expect(t).toContain('This is different now: CPU request of app: from 1 to 253m from 1 to 300m');
  });

  test('a decision that came too late is told as that', () => {
    const decided = approval({ state: 'approved', decision: { by: kim, at } });
    const late = new ProblemError('decided', 409, 'already_decided');
    expect(lateDecision(decided, late, 'approve', 'usr_1')).toBe("Your approval didn't count: Kim approved the change before you.");
    expect(lateDecision({ ...decided, state: 'rejected' }, late, 'reject', 'usr_1')).toBe("Your rejection didn't count: Kim rejected the change before you.");
    expect(lateDecision(decided, new Error('no answer'), 'approve', 'usr_2')).toBeUndefined();
    expect(lateDecision(approval({ state: 'ended' }), new ProblemError('ended', 409, 'approval_ended'), 'approve', 'usr_1')).toContain('Nothing was approved');
  });

  test('buttons follow what the server says', () => {
    const own = panel(change({ approval: approval({ mayDecide: { approve: false, reject: true, code: 'own_request' } }) }));
    expect(own).toContain('somebody else has to approve');
    expect(own).not.toContain('Approve these values');
    expect(own).toContain('Reject');
    const other = panel(change({ approval: approval({ mayDecide: { approve: false, reject: false, code: 'new_code', message: 'Not on Fridays.' } }) }));
    expect(other).toContain('Not on Fridays.');
    expect(other).not.toContain('Comment');
    expect(panel(change({ approval: approval({ mayDecide: undefined }) }))).not.toContain('Approve these values');
    expect(panel(change({ approval: approval({ state: 'approved', mayDecide: undefined }) }))).not.toContain('Comment');
  });

  test('are for people who signed in and have the role', () => {
    expect(isApprover(serverInfo({ caller: person({}, { role: 'approver', namespaces: ['shop'] }) }))).toBe(true);
    expect(isApprover(serverInfo({ caller: person({}, { role: 'operator' }) }))).toBe(false);
    expect(isApprover(serverInfo({ caller: { ...ADMIN, credential: 'personalToken' } }))).toBe(false);
    expect(keepsApprovals(serverInfo({ missing: [{ feature: 'approvals', reason: 'x' }] }), signIn)).toBe(false);
    expect(keepsApprovals(serverInfo(), undefined)).toBe(false);
  });

  test('names the person who asked for the change, or an unknown API key, before Sartor', () => {
    const sartor = { kind: 'system' as const, id: 'sartor', name: 'sartor' };
    const carol = { kind: 'person' as const, id: 'usr_1', name: 'Carol' };
    expect(requestedByText({ requestedBy: sartor, approval: approval({ requesters: [carol] }) })).toBe('Carol');
    expect(requestedByText({ requestedBy: sartor, approval: approval({ requesters: [], requesterUnknown: true }) })).toBe("An API key whose person isn't known");
    expect(requestedByText({ requestedBy: sartor, approval: approval({ requesters: [carol], requesterUnknown: true }) })).toBe("Carol, an API key whose person isn't known");
    expect(requestedByText({ requestedBy: sartor, approval: approval({ requesters: [], requesterUnknown: false }) })).toBe('sartor');
    expect(requestedByText({ requestedBy: carol })).toBe('Carol');
    expect(requestedByText({})).toBeUndefined();
  });
});
