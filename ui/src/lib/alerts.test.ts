import { describe, expect, test } from 'bun:test';
import { alertAttention, costText, distance, duration, evidenceNote, fixReason, fixValues, fixWaits, hasEvidence, incidentView, knowsFixes, logsNote, messageView, noFixNote, placeOf, safeURL, serviceName, severityView, sinceDays, stateView, type Alert } from './alerts';
import type { Schemas } from './v2/client';

const NOW = Date.parse('2026-12-30T14:00:00Z');
const MINUTE = 60_000;
const DAY = 24 * 60 * MINUTE;
const time = (minutesAgo: number) => new Date(NOW - minutesAgo * MINUTE).toISOString();
const alert = (more: Partial<Alert> = {}): Alert => ({ id: 'alr_1', receiver: 'alertmanager', state: 'firing', severity: 'critical', title: 'Out of memory', generation: 1, openedAt: time(18), lastSeenAt: time(1), signalCount: 1, ...more });

test('durations are rounded down to one unit', () => {
  expect([30_000, 60_000, 119 * MINUTE, 47 * 60 * MINUTE, 2 * DAY, NaN, -5].map(duration)).toEqual(['less than a minute', '1 minute', '1 hour', '47 hours', '2 days', 'less than a minute', 'less than a minute']);
});

test('the distance to the start of an alert says before or after', () => {
  expect(distance(NOW - 80 * MINUTE, NOW)).toBe('1 h 20 min before');
  expect(distance(NOW + 60 * MINUTE, NOW)).toBe('1 h after');
  expect(distance(NOW + 10_000, NOW)).toBe('at the same time');
});

test('only https addresses without a user become links', () => {
  expect(safeURL('https://alerts.example.com/a?b=c')).toBe('https://alerts.example.com/a?b=c');
  for (const url of ['http://example.com', 'javascript:alert(1)', 'JAVASCRIPT:alert(1)', 'data:text/html,x', '//example.com', '/alerts', 'https://user:pass@example.com', 'https://example.com@evil.example', '', undefined]) expect(safeURL(url), url).toBeUndefined();
});

describe('states', () => {
  test('an alert that nobody ended is not called resolved', () => {
    expect(stateView(alert(), NOW)).toEqual({ label: 'Firing', tone: 'bad', text: 'Firing for 18 minutes' });
    expect(stateView(alert({ state: 'resolved', endedAt: time(3) }), NOW).text).toBe('Resolved after 15 minutes');
    expect(stateView(alert({ generation: 2, openedAt: time(90) }), NOW).text).toBe('Firing again, first 1 hour ago');
    expect(stateView(alert({ generation: 2, openedAt: time(90), state: 'resolved', endedAt: time(3) }), NOW).text).toBe('Resolved 3 minutes ago');
    const lost = stateView(alert({ state: 'lost', lastSeenAt: time(2 * 24 * 60), endedAt: time(60) }), NOW);
    expect(lost).toEqual({ label: 'No news', tone: 'neutral', text: 'No news for 2 days, and nobody said that it is over' });
  });

  test('names of a newer server are shown and never look good', () => {
    const states = [stateView(alert({ state: 'muted' as Alert['state'] }), NOW), incidentView({ state: 'paused' as 'firing', severity: 'info' }), severityView('toString'), messageView('constructor')];
    expect(states.map((s) => s.tone)).toEqual(['neutral', 'neutral', 'neutral', 'neutral']);
    expect(serviceName('constructor')).toBe('constructor');
  });

  test('a private incident says that its state is unknown', () => {
    expect(incidentView({ state: 'unknown', severity: 'unknown' })).toEqual({ label: 'Private, state unknown', tone: 'neutral' });
  });
});

test('missing evidence is never taken for complete', () => {
  expect(evidenceNote({ status: 'ready' })).toBeUndefined();
  for (const status of ['pending', 'partial', 'off', 'notAllowed', 'notRecorded', 'notSupported', 'agentTooOld', 'gone', 'unavailable', 'noWorkload', 'somethingNew', 'toString']) expect(evidenceNote({ status: status as 'off' })?.title, status).toBeTruthy();
  expect(['ready', 'partial', 'off', 'somethingNew'].map((status) => hasEvidence({ status: status as 'off' }))).toEqual([true, true, false, false]);
});

test('the note above the logs says which lines they are, and never that all is there', () => {
  const log = (beforeStart?: boolean) => ({ pod: 'cart-1', container: 'app', previous: false, source: 'agent', lines: [{ text: 'a' }], truncated: true, redacted: 0, readAt: time(0), beforeStart });
  const title = (status: 'ready' | 'partial', ...items: ReturnType<typeof log>[]) => logsNote({ status, items })?.title;
  expect(title('partial', log(true))).toBe('These lines are from before the alert, not from when it started');
  expect(title('partial', log(true), log())).toBe('Some of these lines are only from before the alert');
  expect(title('partial', log())).toBe('Some of it is missing');
  expect(title('partial', { ...log(true), lines: [] })).toBe('Some of it is missing');
  expect(title('partial')).toBe('There are no lines to show');
  expect(title('ready', log())).toBeUndefined();
});

describe('fixes', () => {
  test('only the values that differ are listed', () => {
    const fix = { state: 'ready' as const, before: [{ name: 'app', requests: { memory: '1Gi', cpu: '1' }, limits: { memory: '2Gi' } }], after: [{ name: 'app', requests: { memory: '2Gi', cpu: '1' }, limits: { memory: '3Gi', cpu: '2' } }] };
    expect(fixValues(fix)).toEqual([
      { container: 'app', label: 'Memory request', from: '1Gi', to: '2Gi' },
      { container: 'app', label: 'Memory limit', from: '2Gi', to: '3Gi' },
      { container: 'app', label: 'CPU limit', from: 'none', to: '2' },
    ]);
    expect(fixValues({ state: 'pending' })).toEqual([]);
  });

  test('the text of the server comes before that of a reason', () => {
    expect(fixReason({ state: 'ready', reason: 'OOMKilled', message: 'Three times' })).toBe('Three times');
    expect(fixReason({ state: 'ready', reason: 'OOMKilled' })).toContain('too low');
    expect(fixReason({ state: 'ready', reason: 'New' })).toBe('New');
    expect(fixReason({ state: 'ready' })).toBeUndefined();
  });

  test('a server that can not work out fixes is told from an alert without one', () => {
    expect(knowsFixes({ state: 'notPossible', reason: 'NotSupported' })).toBe(false);
    expect(knowsFixes({ state: 'notPossible', reason: 'NoResourceProblem' })).toBe(true);
  });

  test('why there is no fix is never said as if nothing was wrong', () => {
    const title = (reason: string, more: Partial<Schemas['AlertFix']> = {}) => noFixNote({ state: 'notPossible', reason, ...more })?.title;
    expect(['ChangesNotRecorded', 'OtherChange', 'UsageUnknown'].map((r) => title(r))).toEqual(Array(3).fill("Sartor can't tell what would help"));
    expect(noFixNote({ state: 'notPossible', reason: 'ChangesNotRecorded' })?.kind).toBe('notRecorded');
    expect(title('GuardrailLimit')).toBe('The settings leave no room for a fix');
    expect(title('AlreadyInGit')).toBe('Git has these values already');
    expect(title('FixMerged', { outcome: 'didNotHelp' })).toBe('The fix did not help');
    expect(title('FixMerged', { outcome: 'other' as 'helped' })).toBe('There is no fix to propose');
    expect(title('Rejected', { state: 'blocked' })).toBe('Somebody decided against this fix');
    expect(noFixNote({ state: 'ready' })).toBeUndefined();
  });

  test('a fix that waits has no pull request yet', () => {
    expect(['Waiting', 'WaitingForApproval', 'OOMKilled', 'AlreadyInGit'].map((reason) => fixWaits({ state: 'alreadyOpen', reason }))).toEqual([true, true, false, false]);
  });

  test('costs have a sign', () => {
    expect([12, 0, -12].map((difference) => costText({ difference, currency: 'USD' }))).toEqual(['+$12 per month', 'The same', '−$12 per month']);
  });
});

test('a place without a workload says so', () => {
  expect(placeOf(alert({ workload: { cluster: 'east', namespace: 'shop', kind: 'Deployment', name: 'cart' } as Alert['workload'] }))).toBe('cart, shop in east');
  expect(placeOf(alert({ cluster: 'east' }))).toBe('No workload found, in east');
  expect(placeOf(alert())).toBe('No workload and no cluster found');
});

test('the period stays the same for an hour', () => {
  expect(sinceDays('1', NOW + 59 * MINUTE)).toBe('2026-12-29T14:00:00.000Z');
  expect(sinceDays('', NOW)).toBeUndefined();
  expect(sinceDays('99', NOW)).toBeUndefined();
});

test('Home gets the most severe alerts, and how many more there are', () => {
  const items = [alert({ id: 'w', severity: 'warning', openedAt: time(1) }), ...Array.from({ length: 5 }, (_, i) => alert({ id: `c${i}`, openedAt: time(i + 2) }))];
  const attention = alertAttention({ items, total: 40 }, NOW);
  expect(attention.map((a) => a.id)).toEqual(['alert:c0', 'alert:c1', 'alert:c2', 'alert:c3', 'alert:c4', 'alerts:more']);
  expect(attention[5].title).toBe('35 more alerts firing');
  expect(alertAttention({ items: items.slice(0, 1), total: 1 }, NOW)).toHaveLength(1);
  expect(alertAttention({ items: [], total: 0 }, NOW)).toEqual([]);
});
