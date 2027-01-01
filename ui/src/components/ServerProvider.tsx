import { useMemo, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { serverState, ServerContext } from '@/lib/server';
import { clustersQuery, serverInfoQuery, sessionQuery } from '@/lib/v2/queries';
import { SignInGate } from './sign-in/SignInGate';

/** Loads what the server is, what the caller may see and which clusters there are. */
export function ServerProvider({ children }: { children: ReactNode }) {
  const info = useQuery(serverInfoQuery()).data;
  const clusters = useQuery({ ...clustersQuery(), enabled: !!info }).data;
  const session = useQuery(sessionQuery()).data;
  const state = useMemo(() => serverState(info, clusters, session), [info, clusters, session]);
  return (
    <ServerContext value={state}>
      <SignInGate>{children}</SignInGate>
    </ServerContext>
  );
}
