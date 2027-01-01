import { applyingIn } from '../applying.ts';
import { problem, type MockContext, type MockRoute } from '../types.ts';

function applying({ scenario, fleet, params, ago }: MockContext) {
  const { cluster } = params;
  if (!scenario.clusters.includes(cluster)) return problem(404, 'not_found', 'There is no such cluster');
  if (!scenario.applies?.includes(cluster)) return { cluster, canApply: false, brakes: [], namespaces: [] };
  return applyingIn(cluster, fleet.changes, ago);
}

export const applyingRoutes: MockRoute[] = [{ path: '/clusters/:cluster/applying', answer: applying }];
