import type { Schemas } from './v2/client';

type Info = Schemas['ServerInfo'] | undefined;

interface Grant {
  role: string;
  clusters?: string[];
  namespaces?: string[];
}

/** Servers that know access rules list each right; others only send one role and its clusters. */
function grantsOf(info: Info): Grant[] {
  if (!info) return [];
  const { grants } = info.caller as { grants?: Grant[] };
  return grants ?? [{ role: info.caller.role, clusters: info.caller.clusters }];
}

const fits = (pattern: string, name: string) => new RegExp(`^${pattern.split('*').map((part) => part.replace(/[.+?^${}()|[\]\\]/g, '\\$&')).join('.*')}$`).test(name);
const covers = (names: string[] | undefined, name: string | undefined) => !names || (name !== undefined && names.some((n) => fits(n, name)));

/** Undefined for what isn't in a cluster, which only rights for everything cover. */
type Place = { cluster?: string; namespace?: string } | undefined;

const holds = (info: Info, roles: string[], place: Place) => grantsOf(info).some((g) => roles.includes(g.role) && covers(g.clusters, place?.cluster) && covers(g.namespaces, place?.namespace));

/*
 * The server decides in the end. This only keeps controls away that it would refuse.
 */

/** Whether some right is for every namespace of a cluster. */
export const seesAllNamespaces = (info: Info, cluster: string): boolean => grantsOf(info).some((g) => !g.namespaces && covers(g.clusters, cluster));

/** Incidents, alert routes, and alerts without a cluster are only for them. */
export const seesEverything = (info: Info): boolean => grantsOf(info).some((g) => !g.clusters && !g.namespaces);

/** Integrations and alert routes are for all clusters, so the role has to be too. */
export const managesAlerts = (info: Info): boolean => !!info?.caller.authenticated && holds(info, ['admin'], undefined);

/** Without sign-in and keys everybody has every role, but the server only does this for somebody it knows. */
export const mayFix = (info: Info, place: Place): boolean => !!info?.caller.authenticated && holds(info, ['operator', 'admin'], place);

export const mayReadLogs = (info: Info, place: Place): boolean => !!info?.caller.authenticated && holds(info, ['operator', 'approver', 'admin'], place);
