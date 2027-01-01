import { ACTOR } from '../fleet.ts';
import { PERSON, PLATFORM, SHOP } from '../scenarios.ts';
import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';

const withDatabase = (answer: (context: MockContext) => object) => (context: MockContext) =>
  context.scenario.database === 'none' ? problem(501, 'database_required', 'This needs a server with a database') : answer(context);

function rules({ scenario, ago }: MockContext): Schemas['AccessRule'][] {
  if (scenario.empty) return [];
  const times = { source: 'api', revision: 1, createdAt: ago(300), updatedAt: ago(300), createdBy: ACTOR, updatedBy: ACTOR };
  const forGroups: Schemas['AccessRule'][] = [
    { ...times, name: 'platform-admins', description: 'The platform team runs Sartor', subject: { type: 'scimGroup', provider: 'main', ...PLATFORM }, role: 'admin' },
    { ...times, name: 'shop-approvers', description: 'On-call approves changes in production', subject: { type: 'scimGroup', provider: 'main', ...SHOP }, role: 'approver', clusters: ['prod-east'] },
    { ...times, name: 'partner-viewers', subject: { type: 'group', provider: 'partners', id: 'consultants' }, role: 'viewer', clusters: ['staging'] },
  ];
  return [
    ...(scenario.signIn ? forGroups : []),
    {
      name: 'shop-operators',
      description: 'Operators for the shop namespace in production',
      subject: { type: 'apiKey', id: 'key_shop', name: 'shop-ci' },
      role: 'operator',
      clusters: ['prod-east', 'prod-west'],
      namespaces: ['shop'],
      source: 'api',
      revision: 2,
      createdAt: ago(720),
      updatedAt: ago(48),
      createdBy: ACTOR,
      updatedBy: ACTOR,
    },
    {
      name: 'staging-viewers',
      description: 'Read-only access to staging',
      subject: { type: 'apiKey', id: 'key_stage', name: 'staging-dashboard' },
      role: 'viewer',
      clusters: ['staging'],
      source: 'api',
      revision: 1,
      createdAt: ago(480),
      updatedAt: ago(480),
      createdBy: ACTOR,
      updatedBy: ACTOR,
    },
  ];
}

function keys({ scenario, ago }: MockContext): Schemas['ApiKeyList']['items'] {
  if (scenario.empty) return [];
  return [
    { id: 'key_shop', name: 'shop-ci', role: 'viewer', state: 'active', createdAt: ago(900), expiresAt: ago(-2000) },
    { id: 'key_stage', name: 'staging-dashboard', role: 'viewer', state: 'active', createdAt: ago(600), expiresAt: ago(-2000) },
  ];
}

function events({ scenario, ago }: MockContext): Schemas['AuditEvent'][] {
  if (scenario.empty) return [];
  return [
    {
      id: 'evt_1',
      time: ago(2),
      action: 'access_rule.update',
      result: 'succeeded',
      actor: ACTOR,
      object: { type: 'accessRule', id: 'shop-operators', name: 'shop-operators' },
      operationId: 'op_1',
    },
    {
      id: 'evt_2',
      time: ago(18),
      action: 'policy.update',
      result: 'succeeded',
      actor: ACTOR,
      object: { type: 'policy', id: 'production-guardrails', name: 'production-guardrails', cluster: 'prod-east' },
      operationId: 'op_2',
    },
    ...(scenario.restored
      ? [{ id: 'evt_4', time: ago(20), action: 'scim.remove_members', result: 'succeeded' as const, actor: { kind: 'system' as const, name: 'server sessions end-all' }, object: { type: 'scimProvider', id: 'main' }, details: { members: 3, why: 'The database was restored from a backup' } }]
      : []),
    {
      id: 'evt_3',
      time: ago(45),
      action: 'override.update',
      result: 'succeeded',
      actor: ACTOR,
      object: { type: 'workload', id: 'checkout-api', name: 'checkout-api', cluster: 'prod-east', namespace: 'shop' },
      operationId: 'op_3',
    },
  ];
}

const session = ({ scenario: { signIn, caller, server } }: MockContext): Schemas['Session'] => ({
  signIn: signIn ?? { enabled: false, providers: [], recovery: false },
  ...(signIn && server !== 'signedOut' && { caller }),
});

function people({ scenario, ago }: MockContext): Schemas['User'][] {
  if (!scenario.signIn) return [];
  const { id, name, email } = PERSON;
  const user = (user: Pick<Schemas['User'], 'id' | 'name'> & Partial<Schemas['User']>): Schemas['User'] => {
    const groupDetails = (scenario.restored && user.provider !== 'partners' ? [] : user.groupDetails) ?? [];
    return { provider: 'main', active: true, scim: true, sessions: 0, personalTokens: 0, createdAt: ago(1500), ...user, groupDetails, groups: groupDetails.map((g) => g.id) };
  };
  const own = scenario.caller.groupDetails;
  return [
    user({ id, name, email, userName: email, groupDetails: own, sessions: 2, personalTokens: 2, lastSignInAt: ago(6) }),
    user({ id: 'usr_dana', name: 'Dana Whitfield', email: 'dana@example.com', groupDetails: [SHOP], sessions: 1, lastSignInAt: ago(30) }),
    user({ id: 'usr_jonas', name: 'Jonas Berg', email: 'jonas@example.com', groupDetails: [PLATFORM, SHOP], active: false, lastSignInAt: ago(900) }),
    user({ id: 'usr_mira', name: 'Mira Sato', email: 'mira@example.com', groupDetails: [SHOP] }),
    user({ id: 'usr_robin', name: 'Robin Clarke', email: 'robin@partner.example', provider: 'partners', scim: false, groupDetails: [{ id: 'consultants' }], sessions: 1, lastSignInAt: ago(50) }),
  ];
}

function groups({ scenario, ago }: MockContext): Schemas['Group'][] {
  if (!scenario.signIn) return [];
  const group = { provider: 'main', adminGroup: false, createdAt: ago(1500) };
  const sent: Schemas['Group'][] = [
    { ...group, ...PLATFORM, externalId: '00g-platform', members: 1, adminGroup: true },
    { ...group, ...SHOP, externalId: '00g-shop', members: 2 },
    { ...group, id: 'grp_finance', name: 'Finance', externalId: '00g-finance', members: 0 },
  ];
  return scenario.restored ? sent.map((g) => ({ ...g, members: 0 })) : sent;
}

const found = <T extends { name: string }>(items: T[], { query }: MockContext): { items: T[] } => {
  const search = query.get('search')?.toLowerCase() ?? '';
  return { items: items.filter((item) => item.name.toLowerCase().includes(search)) };
};

const providers = ({ scenario, ago }: MockContext): Schemas['ScimProvider'][] =>
  (scenario.signIn?.providers ?? [])
    .filter((p) => p.scim)
    .map(({ id, name }) => ({ id, name, baseUrl: `https://sartor.example.com/scim/v2/${id}`, users: 4, groups: 3, lastRequestAt: ago(0.2), ...(scenario.restored && { syncNeededSince: ago(20), adminGroupProblem: { code: 'empty', message: scenario.problems?.[0].message ?? 'Nobody active is in the admin group' } }), groupRulesWithoutEffect: 0 }));

const tokens = ({ scenario, ago }: MockContext): Schemas['PersonalToken'][] =>
  scenario.signIn
    ? [
        { id: 'pat_editor', name: 'Editor on my laptop', access: 'read', createdAt: ago(200), expiresAt: ago(-520), lastUsedAt: ago(3) },
        { id: 'pat_script', name: 'Weekly report', access: 'write', createdAt: ago(40), expiresAt: ago(-2000) },
      ]
    : [];

export const accessRoutes: MockRoute[] = [
  { path: '/auth/session', answer: session },
  { path: '/auth/tokens', answer: (c) => ({ items: tokens(c) }) },
  { path: '/users', answer: withDatabase((c) => found(people(c), c)) },
  { path: '/groups', answer: withDatabase((c) => found(groups(c), c)) },
  { path: '/scim-providers', answer: withDatabase((c) => ({ items: providers(c) })) },
  { path: '/access-rules', answer: withDatabase((c) => ({ items: rules(c) })) },
  {
    path: '/access-rules/:rule',
    answer: withDatabase((c) => rules(c).find((r) => r.name === c.params.rule) ?? problem(404, 'not_found', `There is no access rule ${c.params.rule}`)),
  },
  { path: '/api-keys', answer: withDatabase((c) => ({ items: keys(c) })) },
  { path: '/audit-events', answer: withDatabase((c) => ({ items: events(c) })) },
];
