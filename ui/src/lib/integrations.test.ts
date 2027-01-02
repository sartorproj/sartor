import { expect, test } from 'bun:test';
import { contactText, envFile, groupIntegrations, integrationAttention, integrationState, isMissing, kindText, needText, secretCommand, settingsRows, type Integration } from './integrations';
import type { Schemas } from './v2/client';

const NOW = Date.parse('2026-12-30T14:00:00Z');
const ago = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString();
const integration = (more: Partial<Integration> = {}): Integration => ({ id: 'slack', name: 'Slack', kinds: ['messaging'], state: 'connected', testable: true, settings: [], docsURL: 'https://docs.example.com', configuredBy: 'environment', ...more });

test('a state of a newer server never looks connected', () => {
  expect(integrationState('connected').tone).toBe('good');
  expect(integrationState('toString')).toEqual({ label: 'toString', tone: 'neutral' });
  expect(kindText(['alerts', 'constructor'])).toBe('Alerts, constructor');
});

test('the line says what is wrong, or what was heard last', () => {
  expect(contactText(integration({ checkedAt: ago(60) }), NOW)).toBe('Checked 1 hour ago');
  expect(contactText(integration({ checkedAt: ago(60), lastSignalAt: ago(3) }), NOW)).toBe('Last alert 3 minutes ago');
  expect(contactText(integration({ checkedAt: ago(60), lastSignalAt: ago(3), lastPollAt: ago(1) }), NOW)).toBe('Read incidents 1 minute ago');
  expect(contactText(integration({ clusters: [{ cluster: 'east', state: 'connected', lastContactAt: ago(1) }] }), NOW)).toBe('Last contact 1 minute ago');
  expect(contactText(integration({ state: 'failed', checkedAt: ago(1) }), NOW)).toBe('Sartor could not reach it');
  expect(contactText(integration({ state: 'notChecked' }), NOW)).toBe('Nobody has tested it yet');
  expect(contactText(integration({ state: 'notChecked', testable: false, message: 'Nothing was sent yet' }), NOW)).toBe('Nothing was sent yet');
  expect(contactText(integration({ state: 'notConfigured', checkedAt: ago(1) }), NOW)).toBeUndefined();
});

test('forwarding says what was sent and what was not', () => {
  const to = (forwarding: Schemas['ForwardingStatus'], more: Partial<Integration> = {}) => contactText(integration({ kinds: ['forwarding'], testable: false, forwarding, ...more }), NOW);
  expect(to({ waiting: 0, failed: 0 })).toBe('Nothing was sent yet');
  expect(to({ waiting: 0, failed: 0, lastSentAt: ago(3) })).toBe('Last alert sent 3 minutes ago');
  expect(to({ waiting: 4, failed: 1, lastSentAt: ago(3) })).toBe('Last alert sent 3 minutes ago, 4 waiting, 1 given up today');
  expect(to({ waiting: 4, failed: 1 }, { state: 'failed', message: 'the credential was refused' })).toBe('The credential was refused');
  expect(kindText(['forwarding'])).toBe('Forwarding');
  expect(groupIntegrations([integration({ kinds: ['forwarding'] })], undefined, NOW).map((g) => g.id)).toEqual(['forwarding']);
});

const settings = {
  gitProvider: { type: 'gitlab', connected: false, message: 'The token expired' },
  argoCD: { enabled: true, connected: true },
  flux: { enabled: true },
  openCost: { enabled: false },
} as unknown as Schemas['Settings'];

test('settings say when a connection was not checked', () => {
  expect(settingsRows(settings).map((r) => [r.name, r.state])).toEqual([['GitLab', 'failed'], ['Argo CD', 'connected'], ['Flux', 'notChecked'], ['OpenCost', 'notConfigured']]);
  expect(settingsRows({ ...settings, gitProvider: { type: 'github' } })[0]).toMatchObject({ state: 'notChecked', text: undefined });
  expect(settingsRows({ ...settings, gitProvider: { type: 'github', connected: false, message: 'the token expired. Replace it' } })[0].text).toBe('The token expired. Replace it.');
  expect(settingsRows(undefined)).toEqual([]);
});

test('each integration is there once, with the failed ones first', () => {
  const items = [integration({ id: 'loki', kinds: ['logs'], state: 'notConfigured' }), integration({ id: 'prometheus', kinds: ['metrics'] }), integration({ id: 'both', kinds: ['alerts', 'metrics'], state: 'failed' }), integration({ id: 'new', kinds: ['tickets' as 'logs'] })];
  const groups = groupIntegrations(items, settings, NOW);
  expect(groups.map((g) => [g.id, g.rows.map((r) => r.id)])).toEqual([['alerts', ['both']], ['metrics', ['prometheus', 'new', 'loki']], ['git', ['git', 'argocd', 'flux', 'opencost']]]);
});

test('the guide has places for values and never a value', () => {
  expect(envFile([{ name: 'A_TOKEN', secret: true, required: true, set: true }, { name: 'A_URL', secret: false, required: true, set: false, default: 'https://a.example.com' }, { name: 'A_OTHER', secret: false, required: false, set: true }])).toBe('A_TOKEN=<secret>\nA_URL=<https://a.example.com>');
  expect(secretCommand('slack')).toContain('--from-env-file=sartor-slack.env');
});

test('Home gets only what failed', () => {
  const attention = integrationAttention([integration(), integration({ id: 'teams', name: 'Teams', state: 'failed', message: 'Status 404' }), integration({ id: 'a', state: 'failed' })]);
  expect(attention.map((a) => a.text)).toEqual(['Status 404.', 'The last check failed.']);
});

test('one alternative is enough', () => {
  const setting = (name: string, more: object) => ({ name, secret: true, required: false, set: false, ...more });
  const key = setting('KEY', { alternative: true });
  const secret = setting('SECRET', { alternative: true });
  const other = setting('OTHER', {});
  const none = [key, secret, other];
  expect(none.map((s) => isMissing(s, none))).toEqual([true, true, false]);
  expect(none.map((s) => needText(s, none))).toEqual(['Required without SECRET.', 'Required without KEY.', 'Optional.']);
  const one = [{ ...key, set: true }, secret, other];
  expect(one.map((s) => isMissing(s, one))).toEqual([false, false, false]);
  const required = setting('URL', { required: true });
  expect([isMissing(required, [required]), needText(required, [required])]).toEqual([true, 'Required.']);
});
