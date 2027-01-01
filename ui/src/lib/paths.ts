import type { components } from './v2/schema';

export type WorkloadRef = Pick<components['schemas']['WorkloadIdentity'], 'cluster' | 'namespace' | 'kind' | 'name'> & { group?: string; component?: string };

/** The groups whose kinds need no group to be found, unless another group has a kind of the same name. */
const COMMON_GROUPS = new Set(['', 'apps', 'batch']);

/** The kind as the API v2 takes it: "Deployment", or "Cluster.postgresql.cnpg.io". */
export const kindSelector = ({ kind, group = '' }: Pick<WorkloadRef, 'kind' | 'group'>): string => (COMMON_GROUPS.has(group) ? kind : `${kind}.${group}`);

/** The page of a workload, or one of its tabs. */
export function workloadPath(w: WorkloadRef, tab?: string): string {
  const [cluster, namespace, kind, name] = [w.cluster, w.namespace, kindSelector(w), w.name].map(encodeURIComponent);
  const path = `/clusters/${cluster}/namespaces/${namespace}/workloads/${kind}/${name}${tab ? `/${tab}` : ''}`;
  return w.component ? `${path}?component=${encodeURIComponent(w.component)}` : path;
}

/** Where only the Tailoring is known. The page looks up its workload and goes on to workloadPath. */
export function tailoringPath(namespace: string, name: string, cluster = ''): string {
  const path = `/tailorings/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;
  return cluster ? `/clusters/${encodeURIComponent(cluster)}${path}` : path;
}

/** How a Tailoring is shown; for workloads without one, only the namespace may be known. */
export const tailoringName = ({ namespace, tailoring }: { namespace: string; tailoring: string }) => [namespace, tailoring].filter(Boolean).join('/');

/** The clusters picked with the cluster switch, as they are kept in the URL. */
export function selectedClusters(params: URLSearchParams): string[] {
  return [...new Set(params.getAll('cluster').flatMap((v) => v.split(',')).map((v) => v.trim()).filter(Boolean))];
}

/** The path with the picked clusters added, so that they stay when moving to another page. */
export function withClusters(path: string, clusters: string[]): string {
  if (clusters.length === 0) return path;
  const [pathname, search = ''] = path.split('?', 2);
  const params = new URLSearchParams(search);
  params.delete('cluster');
  for (const cluster of clusters) params.append('cluster', cluster);
  return `${pathname}?${params}`;
}

export const clusterPath = (name: string): string => `/clusters/${encodeURIComponent(name)}`;

export const policyPath = (name: string): string => `/policies/${encodeURIComponent(name)}`;
