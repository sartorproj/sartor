import { describe, expect, test } from 'bun:test';
import { destinationsText, matchText, nextPosition, parseRoute, routeDifferences, routeDraft, type AlertRoute, type RouteDraft } from './alertRoutes';

const route = (more: Partial<AlertRoute> = {}): AlertRoute => ({
  name: 'on-call',
  description: 'Those on call',
  position: 10,
  enabled: true,
  continue: false,
  match: { clusters: ['east'], severities: ['critical'], labels: { team: 'a=b' } },
  destinations: [{ integration: 'slack', channel: 'C1' }],
  revision: 3,
  createdAt: '2026-12-01T00:00:00Z',
  updatedAt: '2026-12-01T00:00:00Z',
  createdBy: { kind: 'user', name: 'example' },
  ...more,
});
const draft = (more: Partial<RouteDraft> = {}): RouteDraft => ({ ...routeDraft(undefined), name: 'new-route', destinations: [{ integration: 'slack', channel: '' }], ...more });
const errors = (more: Partial<RouteDraft>, others: AlertRoute[] = []) => Object.keys(parseRoute(draft(more), others, true).errors);

test('a route that is opened and saved stays the same', () => {
  const r = route({ fallback: { integration: 'teams' } });
  const { input, valid } = parseRoute(routeDraft(r), [], false);
  expect(valid).toBe(true);
  expect(input).toEqual({ description: r.description, position: 10, enabled: true, continue: false, match: r.match, destinations: r.destinations, fallback: { integration: 'teams' } });
});

test('a new route comes after the others, with room in between', () => {
  expect(nextPosition([])).toBe(10);
  expect(nextPosition([{ position: 25 }, { position: 7 }])).toBe(30);
  expect(nextPosition([{ position: 1_000_000 }])).toBe(1_000_000);
});

describe('what is wrong with a route', () => {
  test('names and positions', () => {
    for (const name of ['', 'Upper', '-a', 'a_b', 'a'.repeat(64)]) expect(errors({ name }), name).toEqual(['name']);
    expect(errors({ name: 'on-call' }, [route()])).toEqual(['name']);
    for (const position of ['', '0', '1.5', '-1', '1000001', 'x']) expect(errors({ position }), position).toEqual(['position']);
    expect(errors({ position: '10' }, [route()])).toEqual(['position']);
    expect(errors({ position: '11' }, [route()])).toEqual([]);
  });

  test('labels and destinations', () => {
    expect(errors({ labels: 'team' })).toEqual(['labels']);
    expect(errors({ labels: 'a=1\na=2' })).toEqual(['labels']);
    expect(parseRoute(draft({ labels: ' team = a=b \n\n empty=' }), [], true).input.match).toEqual({ labels: { team: 'a=b', empty: '' } });
    expect(errors({ destinations: [{ integration: '', channel: 'C1' }] })).toEqual(['destinations']);
    expect(errors({ destinations: [{ integration: 'slack', channel: 'C1' }, { integration: 'slack', channel: ' C1 ' }] })).toEqual(['destinations']);
    expect(errors({ destinations: [] })).toEqual([]);
    expect(errors({ fallback: { integration: '', channel: 'C1' } })).toEqual(['fallback']);
    expect(errors({ receivers: Array.from({ length: 21 }, (_, i) => `r${i}`).join() })).toEqual(['match']);
  });
});

test('a rule reads as a sentence', () => {
  expect(matchText({})).toBe('All alerts');
  expect(matchText({ clusters: ['east', 'west'] })).toBe('Alerts in the clusters east or west');
  expect(matchText({ severities: ['critical', 'warning'], namespaces: ['shop'], receivers: ['alertmanager'], labels: { team: 'a' } })).toBe('Critical or warning alerts in the namespace shop, from Alertmanager, with team=a');
  expect(matchText({ severities: ['unknown'] })).toBe('Alerts without a severity');
  expect(matchText({ severities: ['info', 'unknown'] })).toBe('Info alerts and those without a severity');
  expect(destinationsText([])).toBe('No messages');
  expect(destinationsText([{ integration: 'slack', channel: 'C1' }, { integration: 'teams' }])).toBe('Slack, C1; Microsoft Teams, default channel');
});

test('only what somebody else changed is listed', () => {
  expect(routeDifferences(route(), route({ revision: 4 }))).toEqual([]);
  expect(routeDifferences(route(), route({ enabled: false, fallback: { integration: 'teams' } })).map((d) => [d.label, d.before, d.after])).toEqual([['Enabled', 'yes', 'no'], ['If that fails', 'nowhere', 'Microsoft Teams, default channel']]);
});
