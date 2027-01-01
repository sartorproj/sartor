import type { Schemas } from './v2/client';

const CHART = 'oci://ghcr.io/sartorproj/charts/sartor';

/** Installs the agent with the chart. `metrics` says where the usage comes from, as the API has it. */
export function helmCommand({ servers, token, caHash }: Pick<Schemas['ClusterRegistration'], 'servers' | 'token' | 'caHash'>, metrics: string): string {
  const addresses = servers.length > 0 ? servers.join(',') : 'grpcs://SERVER_ADDRESS:8443';
  return [
    `helm upgrade --install sartor ${CHART} -n sartor-system --create-namespace --wait`,
    '--set mode=agent',
    `--set 'agent.server.addresses={${addresses}}'`,
    `--set agent.server.caHash=${caHash}`,
    `--set agent.token=${token}`,
    ...(metrics === 'central' ? [] : ['--set metrics.url=http://prometheus.monitoring.svc:9090']),
  ].join(' \\\n  ');
}

export type Join = 'waiting' | 'refused' | 'connected' | 'noMetrics' | 'ready';

const REFUSALS = ['tokenReused', 'otherCluster', 'clusterRegistered', 'agentTooOld'];

/** Why the server turned away an agent that wanted to register, unless that was before. */
export function refusalOf(agent: Schemas['Agent'] | undefined, before?: Schemas['Agent']): string | undefined {
  const known = new Map(before?.problems.map((p) => [p.code, Date.parse(p.lastAt)]));
  return agent?.problems.find((p) => REFUSALS.includes(p.code) && Date.parse(p.lastAt) > (known.get(p.code) ?? 0))?.message;
}

/** How far an agent is that got a token. `before` is how it was then, if it was here already. */
export function joinOf(agent: Schemas['Agent'] | undefined, before?: Schemas['Agent']): Join {
  if (agent?.state === 'tooOld') return 'refused';
  // A token that was not used yet still has its time.
  if (agent?.state !== 'connected' || agent.tokenExpiresAt || agent.connectedAt === before?.connectedAt) return refusalOf(agent, before) ? 'refused' : 'waiting';
  return agent.metrics?.error ? 'noMetrics' : agent.metrics?.checkedAt ? 'ready' : 'connected';
}
