import { covers } from './names';
import type { Schemas } from './v2/client';

type Info = Schemas['ServerInfo'] | undefined;
type Role = Schemas['AccessRole'];
export type Grant = Schemas['Grant'];

/** Older servers don't send grants. They don't know access rules and most filters of the audit log either. */
const sentGrants = (info: Info): Grant[] | undefined => (info?.caller as Partial<Schemas['Caller']> | undefined)?.grants;

export const knowsGrants = (info: Info): boolean => sentGrants(info) !== undefined;

function grantsOf(info: Info): Grant[] {
  if (!info) return [];
  return sentGrants(info) ?? [{ role: info.caller.role as Role, clusters: info.caller.clusters }];
}

/** Whether `role` can do all that `needed` can. An operator and an approver can each do something the other can't. */
const includes = (role: Role, needed: Role) => role === needed || role === 'admin' || needed === 'viewer';

const holds = (names: string[] | undefined, name: string) => !names || names.some((n) => covers(n, name));

/** What the caller may administer. Without API keys that is nothing. */
const adminGrants = (info: Info): Grant[] => (info?.caller.authenticated ? grantsOf(info).filter((g) => g.role === 'admin' && !g.namespaces) : []);

/*
 * The server decides in the end. This only keeps controls away that it would refuse.
 */

/** Without API keys everyone may write, but not administer. */
export const mayOverride = (info: Info, { cluster, namespace }: { cluster: string; namespace: string }): boolean =>
  grantsOf(info).some((g) => includes(g.role, 'operator') && holds(g.clusters, cluster) && holds(g.namespaces, namespace));

/** Somebody who approves changes can also undo and stop them, but nobody without a key or signing in. Without a namespace it is about the whole cluster. */
export const mayStopChanges = (info: Info, { cluster, namespace }: { cluster: string; namespace?: string }): boolean =>
  !!info?.caller.authenticated && grantsOf(info).some((g) => g.role !== 'viewer' && holds(g.clusters, cluster) && (namespace === undefined ? !g.namespaces : holds(g.namespaces, namespace)));

/** To let changes go on after a pause or stop. */
export const mayResumeChanges = (info: Info, { cluster, namespace }: { cluster: string; namespace?: string }): boolean =>
  !!info?.caller.authenticated && grantsOf(info).some((g) => g.role === 'admin' && holds(g.clusters, cluster) && (namespace === undefined ? !g.namespaces : holds(g.namespaces, namespace)));

export const mayWritePolicies = (info: Info): boolean => adminGrants(info).length > 0;

export const mayAddClusters = (info: Info): boolean => adminGrants(info).some((g) => !g.clusters);

export const mayRenewTokens = (info: Info, cluster: string): boolean => adminGrants(info).some((g) => holds(g.clusters, cluster));

export const mayManageAccess = (info: Info): boolean => knowsGrants(info) && adminGrants(info).some((g) => !g.clusters);

export const mayReadAudit = (info: Info): boolean => knowsGrants(info) && adminGrants(info).length > 0;

/** Everything about nodes needs the right to read at least one whole cluster. */
export const mayReadNodes = (info: Info): boolean => grantsOf(info).some((g) => !g.namespaces);

/** The only clusters whose policies the caller may write; undefined for all. */
export function policyClusters(info: Info): string[] | undefined {
  const grants = adminGrants(info);
  return grants.length === 0 || grants.some((g) => !g.clusters) ? undefined : [...new Set(grants.flatMap((g) => g.clusters!))];
}

/** Who administers some clusters only changes policies that name them in every row, and no others. */
export function mayChangePolicy(info: Info, { scope }: Pick<Schemas['Policy'], 'scope'>): boolean {
  const clusters = policyClusters(info);
  if (!mayWritePolicies(info) || !clusters) return mayWritePolicies(info);
  const own = (names: string[] | undefined) => (names ?? []).every((name) => holds(clusters, name));
  return (
    !scope.otherClusters &&
    !scope.otherNamespaces &&
    !!scope.include?.length &&
    scope.include.every((s) => !!s.clusters?.length && own(s.clusters)) &&
    (scope.exclude ?? []).every((s) => own(s.clusters))
  );
}

const list = (one: string, names: string[]) => `${one}${names.length === 1 ? '' : 's'} ${names.join(', ')}`;

/** "namespace shop in cluster a", "clusters a, b" or "all clusters". */
export function placeText({ clusters, namespaces }: Pick<Grant, 'clusters' | 'namespaces'>): string {
  const where = clusters ? list('cluster', clusters) : 'all clusters';
  return namespaces ? `${list('namespace', namespaces)} in ${where}` : where;
}

/** Whether the first grant is for everything that the second one is for. */
const spans = (a: Grant, b: Grant) => {
  const all = (outer?: string[], inner?: string[]) => !outer || (!!inner && inner.every((name) => holds(outer, name)));
  return all(a.clusters, b.clusters) && all(a.namespaces, b.namespaces);
};

/** The only places the caller sees something in; undefined when that is everything. */
export function limitText(info: Info): string | undefined {
  const grants = grantsOf(info);
  if (grants.length === 0 || grants.some((g) => !g.clusters && !g.namespaces)) return undefined;
  const widest = grants.filter((g, i) => !grants.some((other, j) => i !== j && spans(other, g) && (j < i || !spans(g, other))));
  return widest.map((g) => (g.namespaces ? placeText(g) : g.clusters!.join(', '))).join('; ');
}

/** The caller is known, but may see nothing. */
export const seesNothing = (info: Info): boolean => info?.caller.clusters?.length === 0 || sentGrants(info)?.length === 0;

/** Access rules and the audit log are kept in the database too. */
export const keepsAccess = (info: Info): boolean => info?.database !== 'none' && !info?.missing.some((m) => m.feature === 'accessRules');
export const keepsAudit = (info: Info): boolean => info?.database !== 'none' && !info?.missing.some((m) => m.feature === 'auditEvents');

/** Policies and overrides are kept in the database. */
export const keepsPolicies = (info: Info): boolean => info?.database !== 'none' && !info?.missing.some((m) => m.feature === 'policies');

/** Somebody signed in, so what they may do is about them and not about the key of this UI. */
export const isPerson = (info: Info): boolean => info?.caller.subject?.type === 'person';

/** Why the server can't say what holds nodes; undefined when it can, or doesn't say. */
export const nodeBlockersMissing = (info: Info): string | undefined => info?.missing.find((m) => m.feature === 'consolidation')?.reason;

export const acceptsAgents = (info: Info): boolean => !!info && !info.missing.some((m) => m.feature === 'agents');
