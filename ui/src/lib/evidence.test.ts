import { expect, test } from 'bun:test';
import { alertSpan, causeView, changedBefore, evidenceRows, evidenceSpan, evidenceStart, usageLines } from './evidence';
import type { Schemas } from './v2/client';

type Evidence = Schemas['AlertEvidence'];

const OPENED = '2026-12-30T12:00:00Z';
const START = Date.parse(OPENED);
const HOUR = 3_600_000;
const time = (minutes: number) => new Date(START + minutes * 60_000).toISOString();
const alert = { id: 'a', receiver: 'grafana', state: 'firing', severity: 'critical', title: 'Slow', generation: 1, openedAt: OPENED, lastSeenAt: OPENED, signalCount: 1 } as Schemas['Alert'];
const change = (id: string, minutes: number, type: Schemas['ClusterChangeType'] = 'rollout'): Schemas['ClusterChange'] => ({ id, cluster: 'east', at: time(minutes), count: 1, type, object: { kind: 'Deployment', name: 'cart' } });
const evidence = (more: Partial<Evidence> = {}): Evidence => ({
  generation: 1,
  complete: true,
  cause: { confidence: 'unknown', summary: 'Sartor found nothing that explains it', reasons: [], missing: [] },
  changes: { status: 'ready', items: [] },
  usage: { status: 'ready', containers: [] },
  sizing: { status: 'ready', containers: [] },
  sartorChanges: { status: 'ready', items: [] },
  promotions: { status: 'ready', items: [] },
  logs: { status: 'ready' },
  ...more,
});
const span = alertSpan(OPENED, START + 5 * HOUR);
const row = (id: string, e?: Evidence) => evidenceRows(alert, e, span).find((r) => r.id === id);

test('the time goes from two hours before to one hour after, or to now', () => {
  expect(span).toEqual({ from: START - 2 * HOUR, to: START + HOUR });
  expect(alertSpan(OPENED, START + 600_000).to).toBe(START + 600_000);
  expect(alertSpan(OPENED, START - 1).to).toBeGreaterThan(START);
});

test('a row without events says why, unless everything was read', () => {
  expect(row('changes', evidence())?.state).toBeUndefined();
  expect(row('changes', evidence({ changes: { status: 'agentTooOld', items: [] } }))?.state).toBe('Needs a newer agent');
  expect(row('changes', evidence({ changes: { status: 'partial', items: [] } }))?.state).toBe('Some of it is missing');
  expect(row('changes')).toBeUndefined();
});

test('a gap is in the row that it is about, also without any event', () => {
  const e = evidence({ changes: { status: 'notRecorded', items: [], gaps: [{ cluster: 'east', reason: 'forbidden', types: ['node'] }] } });
  expect(row('kubernetes', e)?.gaps).toMatchObject([{ from: span.from, to: span.to }]);
  expect(row('changes', e)?.state).toBe('Not recorded');
});

test('types of a newer server are among the changes', () => {
  expect(row('changes', evidence({ changes: { status: 'ready', items: [change('new', -5, 'scaled' as 'spec'), change('node', -6, 'node')] } }))?.events.map((e) => e.id)).toEqual(['new']);
});

test('there is no row for promotions without Kargo, but one when it does not answer', () => {
  expect(row('promotions', evidence({ promotions: { status: 'off', items: [] } }))).toBeUndefined();
  expect(row('promotions', evidence({ promotions: { status: 'unavailable', items: [] } }))?.state).toBe("The source didn't answer");
});

test('what changed before is nearest first, with gaps and without warnings', () => {
  const e = evidence({
    changes: {
      status: 'partial',
      items: [change('far', -90), change('near', -5), change('after', 5), change('warning', -1, 'kubernetesEvent')],
      gaps: [
        { cluster: 'east', reason: 'agentAway', from: time(-60), to: time(-30) },
        { cluster: 'east', reason: 'off', from: time(10) },
      ],
    },
  });
  expect(changedBefore(e, START).map((i) => (i.kind === 'change' ? i.change.id : i.kind === 'gap' ? i.gap.reason : i.kind))).toEqual(['near', 'agentAway', 'far']);
});

test('the start is the one that the server used, and is not guessed for an alert that fired again', () => {
  const again = { ...alert, generation: 2 };
  expect(evidenceStart(alert, evidence())).toBe(START);
  expect(evidenceStart(alert)).toBe(START);
  expect(evidenceStart(again)).toBeUndefined();
  expect(evidenceStart(again, evidence({ generation: 2 }))).toBeUndefined();
  expect(evidenceStart(again, { generation: 2, startsAt: time(25) })).toBe(START + 25 * 60_000);
});

test('what changed before an alert fired again is listed and in the picture, with and without the start', () => {
  const again = { ...alert, generation: 2 };
  const e = evidence({ generation: 2, changes: { status: 'ready', items: [change('between', 150)] } });
  const ids = (start?: number) => changedBefore(e, start).flatMap((i) => (i.kind === 'change' ? i.change.id : []));
  const now = START + 4 * HOUR;
  const second = START + 155 * 60_000;
  expect([ids(START), ids(second), ids()]).toEqual([[], ['between'], ['between']]);
  expect(evidenceSpan(again, second, now)).toEqual({ from: second - 2 * HOUR, to: second + HOUR });
  expect(evidenceSpan(again, undefined, now)).toEqual({ from: START - 2 * HOUR, to: now });
  expect(evidenceSpan({ ...again, endedAt: time(200) }, undefined, now)).toEqual({ from: START + 80 * 60_000, to: now });
  expect(evidenceRows(again, e, evidenceSpan(again, second, now), second)[0].events.map((x) => x.label)).toEqual(['First fired', 'Fired again']);
  expect(evidenceRows(again, e, evidenceSpan(again, undefined, now))[0].events.map((x) => x.label)).toEqual(['First fired']);
});

test('a total of restarts is not put at one minute', () => {
  const pods = (restarts: Schemas['EvidencePoint'][]) => row('pods', evidence({ usage: { status: 'ready', containers: [{ container: 'app', restarts }] } }));
  const total = pods([{ at: time(-60) }, { at: time(60), value: 7 }]);
  expect(total?.events).toEqual([]);
  expect(total?.state).toMatch(/^7 restarts between .+ and .+$/);
  expect(pods([{ at: time(-60) }, { at: time(60), value: 0 }])).toBeUndefined();
  expect(pods([{ at: time(0) }, { at: time(1), value: 1 }])?.events).toHaveLength(1);
});

test('usage has gaps and limits, and starts with what the fix is about', () => {
  const points = [{ at: time(-1), value: 1.5 }, { at: time(0) }];
  const e = evidence({
    usage: { status: 'ready', containers: [{ container: 'app', memory: points, cpu: points }, { container: 'silent', memory: [{ at: time(0) }] }] },
    sizing: { status: 'ready', containers: [{ container: 'app', current: { limits: { memory: '2Gi', cpu: '500m' } } }] },
  });
  expect(usageLines(e).map((l) => [l.container, l.resource, l.limit])).toEqual([['app', 'memory', 2], ['app', 'cpu', 0.5]]);
  expect(usageLines(e, { container: 'app', resource: 'cpu' })[0].resource).toBe('cpu');
  expect(usageLines(e)[0].points[1].value).toBeNull();
});

test('the change that the server takes for the cause is listed, also if its clock is a bit late', () => {
  const changes = { status: 'ready' as const, items: [change('later', 0.2), change('fix', 5)] };
  const ids = (e: Evidence) => changedBefore(e, START).flatMap((i) => (i.kind === 'change' ? i.change.id : []));
  expect(ids(evidence({ changes }))).toEqual([]);
  expect(ids(evidence({ changes, cause: { confidence: 'likely', summary: 'A rollout', reasons: [], missing: [], change: 'later' } }))).toEqual(['later']);
});

test('a pull request that is still open has changed nothing', () => {
  const pull = (id: string, more: object) => ({ id, createdAt: time(-60), ...more }) as Schemas['Change'];
  const items = changedBefore(evidence({ sartorChanges: { status: 'ready', items: [pull('open', {}), pull('merged', { mergedAt: time(-30) })] } }), START);
  expect(items.map((i) => i.kind === 'sartor' && i.change.id)).toEqual(['merged']);
});

test('no cause is called certain, whatever a newer server says', () => {
  expect(causeView({ confidence: 'proven' as never }).title).toBe('Possible cause');
  expect(causeView({ confidence: 'unknown' }).title).toBe('Cause not known');
});
