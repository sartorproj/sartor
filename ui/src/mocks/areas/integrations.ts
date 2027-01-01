import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';

type Integration = Schemas['IntegrationStatus'];

const setting = (name: string, set: boolean, more: Partial<Schemas['IntegrationSetting']> = {}): Schemas['IntegrationSetting'] => ({ name, secret: false, required: false, set, ...more });

const docs = (id: string) => `https://docs.example.com/integrations/${id}`;

/** The services with what is wrong with some of them. */
function integrations({ scenario, ago }: MockContext): Integration[] {
  const used = !scenario.empty && scenario.database !== 'none';
  const make = (id: string, name: string, kinds: Integration['kinds'], more: Partial<Integration>): Integration => ({
    id,
    name,
    kinds,
    docsURL: docs(id),
    configuredBy: 'environment',
    state: 'notConfigured',
    testable: true,
    settings: [],
    ...more,
  });
  const secret = { secret: true, required: true };
  return [
    make('alertmanager', 'Alertmanager', ['alerts'], {
      testable: false,
      ...(used && { state: 'connected', lastSignalAt: ago(0.05) }),
      settings: [
        setting('SARTOR_ALERTMANAGER_TOKEN', used, { ...secret, help: 'What Alertmanager sends as its bearer token.' }),
        setting('SARTOR_ALERTMANAGER_CLUSTER_LABEL', false, { default: 'cluster', help: 'The label of alerts with the name of their cluster.' }),
      ],
    }),
    make('grafana', 'Grafana', ['alerts'], { testable: false, ...(used && { state: 'notChecked', message: 'Nothing was received yet' }), settings: [setting('SARTOR_GRAFANA_WEBHOOK_SECRET', used, secret)] }),
    make('kargo', 'Kargo', ['promotions'], {
      configuredBy: 'agent',
      testable: false,
      ...(used && { state: 'connected' }),
      clusters: used
        ? scenario.clusters.map((cluster): Schemas['IntegrationCluster'] =>
            cluster === 'prod-west' ? { cluster, state: 'failed', message: 'The agent was not running', lastContactAt: ago(5) } : cluster === 'staging' ? { cluster, state: 'notConfigured', message: 'Kargo is not installed there' } : { cluster, state: 'connected', lastContactAt: ago(0.02) },
          )
        : [],
    }),
    make('loki', 'Loki', ['logs'], { settings: [setting('SARTOR_LOKI_URL', false, { required: true }), setting('SARTOR_LOKI_TOKEN', false, { secret: true })], rights: ['Read logs'] }),
    make('prometheus', 'Prometheus', ['metrics'], { configuredBy: 'atelier', state: 'connected', checkedAt: ago(0.2), settings: [setting('metricsSource.url', true, { required: true })] }),
    make('slack', 'Slack', ['messaging'], {
      ...(used && { state: 'connected', checkedAt: ago(1.5) }),
      settings: [setting('SARTOR_SLACK_BOT_TOKEN', used, secret), setting('SARTOR_SLACK_CHANNEL', used, { required: true, help: 'The id of the channel for messages without another one.' })],
      rights: ['chat:write', 'channels:read'],
    }),
    make('teams', 'Microsoft Teams', ['messaging'], {
      ...(used && { state: 'failed', message: 'The webhook answered with status 404. It may have been deleted.', checkedAt: ago(0.6) }),
      settings: [setting('SARTOR_TEAMS_WEBHOOK_URL', used, secret)],
    }),
  ];
}

const missing = () => problem(404, 'not_found', 'There is no such integration');
const find = (context: MockContext) => integrations(context).find((i) => i.id === context.params.integration);

/** The release before has none of these endpoints. */
const known = (answer: (context: MockContext) => object) => (context: MockContext) => (context.scenario.previous ? new Response('404 page not found', { status: 404, headers: { 'content-type': 'text/plain' } }) : answer(context));

function test(context: MockContext): object {
  const found = find(context);
  if (!found) return missing();
  if (context.scenario.caller.role !== 'admin' || context.scenario.caller.clusters) return problem(403, 'forbidden', 'This needs the role admin for all clusters');
  if (!found.testable || found.state === 'notConfigured') return problem(409, 'integration_not_testable', 'It is not set up, or can not be tested from here');
  return { ...found, checkedAt: context.ago(0) } satisfies Integration;
}

export const integrationsRoutes: MockRoute[] = [
  { path: '/integrations', answer: known((context) => ({ items: integrations(context) }) satisfies Schemas['IntegrationList']) },
  { path: '/integrations/:integration', answer: known((context) => find(context) ?? missing()) },
  { method: 'POST', path: '/integrations/:integration/test', answer: known(test) },
];
