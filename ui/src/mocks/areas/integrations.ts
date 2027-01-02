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
    make('incidentio', 'incident.io', ['alerts'], {
      ...(used && { state: 'connected', checkedAt: ago(0.4), lastPollAt: ago(0.01) }),
      settings: [
        setting('SARTOR_INCIDENTIO_API_KEY', used, { secret: true, alternative: true, help: 'An API key, with which Sartor reads the incidents. No webhook is needed then' }),
        setting('SARTOR_INCIDENTIO_SIGNING_SECRET', false, { secret: true, alternative: true, help: 'The signing secret of the webhook endpoint, for webhooks' }),
        setting('SARTOR_INCIDENTIO_POLL_INTERVAL', false, { default: '1m', help: 'How often the incidents are read' }),
      ],
      rights: ['View data', 'View on-call resources, if webhooks are set up or alerts are sent there'],
    }),
    make('incidentio-alerts', 'incident.io alert source', ['forwarding'], {
      testable: false,
      ...(used && { state: 'connected', checkedAt: ago(0.1), forwarding: { waiting: 0, failed: 0, lastSentAt: ago(0.1) } }),
      settings: [
        setting('SARTOR_INCIDENTIO_FORWARD_SOURCE_ID', used, { required: true, help: 'The id of an HTTP alert source, which is the last part of its address' }),
        setting('SARTOR_INCIDENTIO_FORWARD_TOKEN', used, { ...secret, help: 'The token of the alert source' }),
        setting('SARTOR_INCIDENTIO_FORWARD_SEVERITIES', false, { help: 'The severities that are sent, such as critical,warning. Without any, all are' }),
      ],
    }),
    make('pagerduty-events', 'PagerDuty events', ['forwarding'], {
      testable: false,
      ...(used && {
        state: 'failed',
        message: 'the service answered with the status 503',
        checkedAt: ago(0.05),
        forwarding: { waiting: 4, failed: 1, lastSentAt: ago(2), lastError: 'the service answered with the status 503', lastErrorAt: ago(0.05), pausedUntil: ago(-0.02) },
      }),
      settings: [
        setting('SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY', used, { ...secret, help: 'The integration key of a service, for the Events API v2' }),
        setting('SARTOR_PAGERDUTY_FORWARD_REGION', false, { default: 'us', help: 'The region of the account: us or eu' }),
      ],
    }),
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
    make('clickhouse', 'ClickHouse', ['logs'], {
      ...(used && { state: 'failed', message: 'The credential was refused: check SARTOR_CLICKHOUSE_USERNAME and SARTOR_CLICKHOUSE_PASSWORD', checkedAt: ago(0.4) }),
      settings: [
        setting('SARTOR_CLICKHOUSE_URL', used, { required: true, help: 'The address of the HTTP interface, such as https://clickhouse.example.com:8443' }),
        setting('SARTOR_CLICKHOUSE_USERNAME', used, { help: 'A user that can read the table. Without one, it is the user default' }),
        setting('SARTOR_CLICKHOUSE_PASSWORD', used, { secret: true, help: 'The password of the user' }),
        setting('SARTOR_CLICKHOUSE_TABLE', false, { default: 'otel_logs', help: 'The table with the logs' }),
        setting('SARTOR_CLICKHOUSE_POD_COLUMN', false, { default: "ResourceAttributes['k8s.pod.name']", help: 'The same for the name of the pod' }),
      ],
      rights: ['SELECT on the table with the logs'],
    }),
    make('loki', 'Loki', ['logs'], {
      ...(used && { state: 'connected', checkedAt: ago(0.4) }),
      settings: [
        setting('SARTOR_LOKI_URL', used, { required: true, help: 'The address of Loki without /loki/api, such as https://loki.example.com' }),
        setting('SARTOR_LOKI_TOKEN', false, { secret: true, help: 'A bearer token, instead of a username and password' }),
        setting('SARTOR_LOKI_TENANT', used, { help: 'The tenant, which is sent as X-Scope-OrgID' }),
        setting('SARTOR_LOKI_NAMESPACE_LABEL', false, { default: 'namespace', help: 'The label with the namespace. It has to be a label of the streams' }),
      ],
      rights: ['Read logs'],
    }),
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
