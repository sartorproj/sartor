import type { components } from '../lib/v2/schema.d.ts';
import { TROUBLED } from './trouble.ts';

type Info = components['schemas']['ServerInfo'];

export interface Scenario {
  description: string;
  clusters: string[];
  /** The only ones that the caller sees. */
  namespaces?: string[];
  database: Info['database'];
  /** Without it, people can't sign in to the server. */
  signIn?: components['schemas']['SignIn'];
  problems?: Info['problems'];
  /** The database was restored, and the identity provider hasn't sent the members of its groups since. */
  restored?: boolean;
  caller: Info['caller'];
  /** The server has nothing to show yet. */
  empty?: boolean;
  /**
   * What is known about the metrics: nothing yet right after the start (`unknown`), or that they don't answer
   * (`failing`). `none` is without an Atelier.
   */
  atelier?: 'unknown' | 'working' | 'failing' | 'none';
  /** The server looked for workloads and found some. */
  found?: { workloads: number; analyzed: number };
  /** The server opens no pull requests. */
  recommends?: boolean;
  /** The clusters whose agents may apply changes without Git. */
  applies?: string[];
  /** What happens to the nodes of a cluster. In all others nothing is emptied. */
  drains?: Record<string, 'waits' | 'runs' | 'away' | 'dryRun' | 'held'>;
  /** Each cluster has something else that goes wrong only in a large installation. */
  trouble?: boolean;
  /** From before it said what it can do: no alerts and no integrations. */
  previous?: boolean;
  /** How many alerts there are beside the usual ones. */
  moreAlerts?: number;
  /** `down` answers with 503, `old` knows no API v2, `signedOut` asks everybody to sign in. */
  server?: 'down' | 'old' | 'signedOut';
}

const CLUSTERS = ['prod-east', 'prod-west', 'staging'];

/** With the rights as newer servers list them, which others don't send. */
function caller(role: 'viewer' | 'operator' | 'admin', clusters?: string[], namespaces?: string[]): Info['caller'] {
  const limit = clusters && { clusters };
  const answer = { role, authenticated: true, ...limit, grants: [{ role, ...limit, ...(namespaces && { namespaces }) }] };
  return answer;
}

const full: Scenario = { description: 'Three clusters, 51 workloads, and some problems', clusters: CLUSTERS, database: 'ready', caller: caller('admin') };

type Caller = Info['caller'];

export const PERSON = { type: 'person', id: 'usr_alex', name: 'Alex Moreno', email: 'alex@example.com', provider: 'main' };
export const PLATFORM = { id: 'grp_platform', name: 'Platform' };
export const SHOP = { id: 'grp_shop', name: 'Shop on-call' };

const signIn: NonNullable<Scenario['signIn']> = {
  enabled: true,
  providers: [
    { id: 'main', name: 'Example ID', type: 'oidc', scim: true },
    { id: 'partners', name: 'Partner login', type: 'saml', scim: false },
  ],
  recovery: false,
};

const session = (grants: Caller['grants'], groups: Array<{ id: string; name: string }>, more: Partial<Caller> = {}): Caller => ({
  role: grants.at(-1)?.role ?? 'none',
  authenticated: true,
  grants,
  credential: 'session',
  subject: PERSON,
  groups: groups.map((g) => g.id),
  groupDetails: groups,
  expiresAt: '2026-12-31T02:00:00Z',
  ...more,
});

const person: Scenario = { ...full, description: 'An admin who signed in', signIn, caller: session([{ role: 'admin' }], [PLATFORM]) };

const noAdmins = 'Nobody active is in the admin group "00g-platform". Add somebody at the identity provider. After a restore of the database, let it send everything again. Until then, the recovery key or an API key with the role admin still work';

export const SCENARIOS = {
  full,
  one: { ...full, description: 'One cluster', clusters: ['prod-east'] },
  empty: { ...full, description: 'Just installed: one cluster, its agent is expected, and nothing was looked at yet', clusters: ['prod-east'], empty: true, atelier: 'unknown', recommends: true },
  fresh: { ...full, description: 'A few minutes after the installation with Helm, seen with the key of the UI', clusters: ['local'], empty: true, atelier: 'working', found: { workloads: 15, analyzed: 4 }, recommends: true, caller: caller('viewer') },
  'fresh-admin': { ...full, description: 'The same, for an admin', clusters: ['local'], empty: true, atelier: 'working', found: { workloads: 15, analyzed: 4 }, recommends: true },
  'fresh-nometrics': { ...full, description: "Just installed, and the metrics don't answer", clusters: ['local'], empty: true, atelier: 'failing', recommends: true },
  'fresh-noatelier': { ...full, description: 'Just installed without the address of the metrics', clusters: ['local'], empty: true, atelier: 'none', recommends: true },
  multi: { ...full, description: 'Nine clusters: some never reported or stopped, workloads were deleted, and metrics queries are too large', clusters: TROUBLED, trouble: true },
  nodb: { ...full, description: 'A server without a database', clusters: ['prod-east'], database: 'none' },
  applying: { ...person, description: 'Two agents apply changes without Git, and one waits for an approval', applies: ['prod-east', 'staging'] },
  'applying-viewer': { ...person, description: 'The same, for someone who may only look', applies: ['prod-east', 'staging'], caller: session([{ role: 'viewer' }], [SHOP]) },
  draining: { ...person, description: 'A plan to empty a node waits for an approval, a node is being emptied, and one cluster only shows plans', drains: { 'prod-east': 'waits', 'prod-west': 'runs', staging: 'dryRun' } },
  'draining-viewer': { ...person, description: 'The same, for someone who may only look', drains: { 'prod-east': 'waits', 'prod-west': 'runs', staging: 'dryRun' }, caller: session([{ role: 'viewer' }], [SHOP]) },
  'draining-trouble': { ...person, description: 'The agent is away while it empties a node, and another cluster is paused after pods did not get ready', drains: { 'prod-west': 'away', 'prod-east': 'held' } },
  viewer: { ...full, description: 'Someone who may only look', caller: caller('viewer') },
  limited: { ...full, description: 'A key for one of the clusters', clusters: ['prod-west'], caller: caller('admin', ['prod-west']) },
  namespace: { ...full, description: 'A key for one namespace', clusters: ['prod-east'], namespaces: ['shop'], caller: caller('operator', ['prod-east'], ['shop']) },
  many: { ...full, description: 'Thousands of alerts', moreAlerts: 3000 },
  previous: { ...full, description: 'A server of the release before, without alerts and integrations', previous: true },
  person,
  approver: { ...person, description: 'Someone who can approve changes in one of the clusters', caller: session([{ role: 'viewer' }, { role: 'approver', clusters: ['prod-east'] }], [SHOP]) },
  partial: {
    ...person,
    description: 'Someone who can approve in one namespace, and only reject a change that is also about another one',
    caller: session([{ role: 'approver', clusters: ['prod-west'], namespaces: ['search'] }], [SHOP]),
  },
  norights: { ...person, description: 'Someone who signed in, but whom no access rule is about', caller: session([], [SHOP], { noAccess: { code: 'no_matching_rule', message: 'No access rule is about you or one of your groups.' } }) },
  restored: { ...person, description: 'An admin with a rule of their own after the database was restored from a backup', restored: true, problems: [{ code: 'adminGroupMissing', message: noAdmins }], caller: session([{ role: 'admin' }], [], { syncNeeded: true }) },
  nogroups: {
    ...person,
    description: 'Someone who had rights only from groups, after the database was restored from a backup',
    restored: true,
    caller: session([], [], {
      syncNeeded: true,
      noAccess: { code: 'sync_needed', message: 'The database was restored from a backup, so all groups of Example ID are empty until it sends them again. An admin has to start a full sync there.' },
    }),
  },
  expired: {
    ...person,
    description: 'Nobody has signed in, and one of the two providers has a problem',
    server: 'signedOut',
    signIn: { ...signIn, providers: signIn.providers.map((p) => (p.id === 'main' ? { ...p, type: 'saml', problem: 'metadata_expired' } : { ...p, type: 'saml', problem: 'certificate_expired' })) },
  },
  certificate: {
    ...person,
    description: 'An admin, and the certificate of a SAML provider has expired',
    signIn: { ...signIn, providers: signIn.providers.map((p) => (p.id === 'partners' ? { ...p, problem: 'certificate_expired' } : p)) },
  },
  signedout: { ...person, description: 'Nobody has signed in yet', server: 'signedOut' },
  down: { ...full, description: "The server doesn't answer", server: 'down' },
  old: { ...full, description: 'A server that is too old for this UI', server: 'old' },
} satisfies Record<string, Scenario>;

export type ScenarioName = keyof typeof SCENARIOS;

export const isScenario = (name: string | null | undefined): name is ScenarioName => !!name && Object.hasOwn(SCENARIOS, name);
