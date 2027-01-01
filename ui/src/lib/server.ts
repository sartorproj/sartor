import { createContext, useCallback, useContext, useMemo } from 'react';
import { useSearchParams } from 'react-router';
import { selectedClusters } from './paths';
import type { Schemas } from './v2/client';

export interface ServerState {
  /** Undefined until the server answered. */
  info?: Schemas['ServerInfo'];
  /** Undefined for servers without sign-in, and until it is known. */
  signIn?: Schemas['SignIn'];
  clusters: Schemas['Cluster'][];
  /** The server can't read its agents now, so clusters can be missing and none has an agent. */
  agentsUnavailable: boolean;
  /** With a single cluster its name only takes space. */
  showClusters: boolean;
}

export const ServerContext = createContext<ServerState>({ clusters: [], agentsUnavailable: false, showClusters: true });

export const useServer = () => useContext(ServerContext);

export function serverState(info: Schemas['ServerInfo'] | undefined, list?: Schemas['ClusterList'], session?: Schemas['Session']): ServerState {
  const clusters = list?.items ?? [];
  return { info, signIn: session?.signIn.enabled ? session.signIn : undefined, clusters, agentsUnavailable: list?.agentsUnavailable === true, showClusters: clusters.length > 1 };
}

/** The clusters picked with the cluster switch; none means all. */
export function useSelectedClusters(): [string[], (clusters: string[]) => void] {
  const [params, setParams] = useSearchParams();
  const key = params.toString();
  const selected = useMemo(() => selectedClusters(new URLSearchParams(key)), [key]);
  const select = useCallback(
    (clusters: string[]) =>
      setParams((current) => {
        const next = new URLSearchParams(current);
        next.delete('cluster');
        for (const cluster of clusters) next.append('cluster', cluster);
        // Another selection has other pages.
        next.delete('offset');
        return next;
      }),
    [setParams],
  );
  return [selected, select];
}

/** Whether a workload is in one of the picked clusters. */
export const inClusters = (selected: string[], cluster: string) => selected.length === 0 || selected.includes(cluster);
