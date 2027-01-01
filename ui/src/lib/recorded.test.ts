import { describe, expect, test } from 'bun:test';
import { alertEvents, CHANGE_TYPES, changeDetail, changeEvent, changeLabel, changesWithGaps, distinctPromotions, EVENT_TYPES, fieldName, fieldText, freightText, gapsBetween, gapText, imageVersion, promotionEvent, promotionPhase, unreadGap, type ClusterChange, type Promotion, type RecorderGap } from './recorded';

const at = (hour: number) => `2026-12-30T${String(hour).padStart(2, '0')}:00:00Z`;
const ms = (hour: number) => Date.parse(at(hour));
const change = (more: Partial<ClusterChange> = {}): ClusterChange => ({ id: 'cc_1', cluster: 'east', at: at(10), count: 1, type: 'rollout', object: { group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'cart' }, ...more });
const gap = (more: Partial<RecorderGap> = {}): RecorderGap => ({ cluster: 'east', reason: 'agentAway', ...more });

test('the version of an image is its tag, or the start of its digest', () => {
  expect(imageVersion('registry.example.com:5000/shop/cart:2.1')).toBe('2.1');
  expect(imageVersion('registry.example.com:5000/cart@sha256:0123456789abcdef')).toBe('0123456789ab');
  expect(imageVersion('registry.example.com:5000/cart')).toBeUndefined();
});

describe('changes', () => {
  const image = (after: string) => ({ path: 'spec.template.spec.containers[name=app].image', before: 'cart:1', after });

  test('a rollout is called after its version, if it has just one', () => {
    expect(changeLabel(change({ fields: [image('cart:2')] }))).toBe('Version 2');
    // A restart lists the image too, and it is the same.
    const same = change({ revision: '4', fields: [{ ...image('cart:2'), before: 'cart:2' }, { path: 'spec.replicas', before: '1', after: '1' }] });
    expect([changeLabel(same), changeDetail(same)]).toEqual(['Revision 4', 'Deployment shop/cart.']);
    const ends = (reason: string) => changeEvent(change({ revision: '4', reason, fields: [{ path: 'status.availableReplicas', after: '1' }] }));
    expect(['Completed', 'ProgressDeadlineExceeded'].map((r) => [ends(r).label, ends(r).tone])).toEqual([['Revision 4 is ready', 'good'], ['Revision 4 is stuck', 'bad']]);
    expect(changeLabel(change({ fields: [image('cart:2'), image('proxy:7')], revision: '42' }))).toBe('Revision 42');
    expect(changeLabel(change())).toBe('New version');
    expect(changeLabel(change({ type: 'kubernetesEvent', reason: 'BackOff', count: 6 }))).toBe('BackOff, 6×');
    expect(changeLabel(change({ type: 'toString' as 'node' }))).toBe('toString');
  });

  test('what was created or deleted was not just changed', () => {
    expect(['Created', 'Deleted', undefined].map((reason) => changeLabel(change({ type: 'spec', reason })))).toEqual(['Deployment created', 'Deployment deleted', 'Settings changed']);
    expect(changeLabel(change({ type: 'config', reason: 'Deleted', object: { kind: 'ConfigMap', name: 'cart-settings' } }))).toBe('ConfigMap cart-settings deleted');
    expect(changeLabel(change({ type: 'spec', reason: 'constructor' }))).toBe('Settings changed');
  });

  test('values that the agent keeps back are not made up', () => {
    expect(fieldText({ path: 'a', withheld: true })).toBe('changed, the agent does not send how');
    expect(fieldText({ path: 'a', after: '2' })).toBe('set to 2');
    expect(fieldText({ path: 'a', before: '1' })).toBe('1 removed');
    expect(fieldName('spec.template.spec.initContainers[name=setup].env[name=A].value')).toBe('setup: env[name=A].value');
    expect(fieldName('spec.replicas')).toBe('replicas');
  });

  test('the detail says when nobody was watching', () => {
    expect(changeDetail(change({ fields: [image('cart:2')], manager: 'argocd', backfilled: true }))).toBe('app: image cart:1 to cart:2. Deployment shop/cart. By argocd. Nobody was watching then, so only the result is known.');
  });
});

describe('gaps', () => {
  test('a gap says why, what can be missing, and how much', () => {
    expect(gapText(gap())).toBe('The agent was not running.');
    expect(gapText(gap({ reason: 'watchFailed' }))).toBe('The agent got no changes from Kubernetes.');
    expect(gapText(gap({ reason: 'forbidden', types: ['node'] }))).toBe('The agent may not read them. Only changes of nodes can be missing.');
    expect(gapText(gap({ reason: 'bufferFull', dropped: 1 }))).toEndWith('At least 1 change is missing.');
    expect(gapText(gap({ reason: 'refused', dropped: 2 }))).toBe('The database could not store them. At least 2 changes are missing.');
    expect([gapText(gap({ reason: 'off' })), gapText(gap({ reason: 'off', to: at(10) }))]).toEqual(['Recording is turned off.', 'Recording was turned off.']);
    expect(gapText(gap({ reason: 'constructor' }))).toBe('Reason: constructor.');
    expect(gapsBetween([gap({ reason: 'somethingNew' })], ms(8), ms(12))).toMatchObject([{ reason: 'Reason: somethingNew.' }]);
  });

  test('open ends reach to the end of the time, and other times are left out', () => {
    expect(gapsBetween([gap()], ms(8), ms(12))).toMatchObject([{ from: ms(8), to: ms(12) }]);
    expect(gapsBetween([gap({ from: at(10) }), gap({ to: at(9) }), gap({ from: at(1), to: at(2) })], ms(8), ms(12))).toMatchObject([{ from: ms(10), to: ms(12) }, { from: ms(8), to: ms(9) }]);
  });

  test('a gap about some types is only in the rows that show them', () => {
    const nodes = [gap({ types: ['node'] })];
    expect(gapsBetween(nodes, ms(8), ms(12), CHANGE_TYPES)).toEqual([]);
    expect(gapsBetween(nodes, ms(8), ms(12), EVENT_TYPES)).toHaveLength(1);
    expect(gapsBetween([gap({ types: [] })], ms(8), ms(12), CHANGE_TYPES)).toHaveLength(1);
  });

  test('what was not read to its end is a gap too', () => {
    expect(unreadGap([ms(11), ms(10)], ms(8))).toMatchObject([{ from: ms(8), to: ms(10) }]);
    expect(unreadGap([], ms(8))).toEqual([]);
  });

  test('gaps stand between the changes, and older ones wait for the next page', () => {
    const changes = [change({ id: 'new', at: at(11) }), change({ id: 'old', at: at(9) })];
    const gaps = [gap({ to: at(10) }), gap({ to: at(5), reason: 'off' }), gap({ from: at(12), reason: 'noAgent' })];
    const read = (more: boolean) => changesWithGaps(changes, gaps, more).map((row) => row.change?.id ?? row.gap?.reason);
    expect(read(true)).toEqual(['noAgent', 'new', 'agentAway', 'old']);
    expect(read(false)).toEqual(['noAgent', 'new', 'agentAway', 'old', 'off']);
    expect(changesWithGaps([], gaps, false)).toHaveLength(3);
  });
});

test('promotions are called after what they bring', () => {
  const freight = { name: 'f3a9c1d27be4aa', alias: 'brisk-otter' };
  expect(freightText({ ...freight, images: [{ repository: 'cart', tag: '2.1' }], charts: [{ repository: 'charts', version: '7.0' }] } as Promotion['freight'])).toBe('2.1, 7.0');
  expect(freightText({ ...freight, images: ['a', 'b', 'c'].map((repository) => ({ repository, tag: '2.1' })), charts: [{ repository: 'charts', version: '7.0' }] } as Promotion['freight'])).toBe('2.1, 7.0');
  expect(freightText(freight as Promotion['freight'])).toBe('brisk-otter');
  expect(freightText(undefined)).toBeUndefined();
  const event = promotionEvent({ id: 'p', cluster: 'east', project: 'cart', stage: 'production', name: 'x', phase: 'Failed', message: 'Closed', createdAt: at(9), startedAt: at(10) } as Promotion);
  expect(event).toMatchObject({ time: ms(10), label: 'Promotion to production', detail: 'Kargo project cart, failed. Closed', tone: 'bad' });
  expect(promotionPhase('New')).toEqual({ label: 'New', tone: 'neutral' });
});

test('a promotion that two agents report is one, and others stay', () => {
  const one = { id: 'p1', cluster: 'east', project: 'cart', stage: 'production', name: 'x', phase: 'Succeeded', freight: { name: 'f', images: [{ repository: 'cart', tag: '2.1' }] }, createdAt: at(9), startedAt: at(10), workloads: [] } as Promotion;
  const others: Promotion[] = [{ ...one, id: 'p3', name: 'y' }, { ...one, id: 'p4', stage: 'staging' }, { ...one, id: 'p5', phase: 'Failed' }, { ...one, id: 'p6', startedAt: at(11) }, { ...one, id: 'p7', freight: { name: 'g', images: [{ repository: 'cart', tag: '2.1' }] } as Promotion['freight'] }];
  expect(distinctPromotions([one, { ...one, id: 'p2', cluster: 'west' }, ...others]).map((p) => p.id)).toEqual(['p1', 'p3', 'p4', 'p5', 'p6', 'p7']);
});

test('the end of an alert is only called resolved when somebody said so', () => {
  const alert = { id: 'a', receiver: 'grafana', severity: 'warning', title: 'Slow', generation: 2, openedAt: at(9), lastSeenAt: at(10), signalCount: 1 } as const;
  const labels = (more: object) => alertEvents({ ...alert, state: 'firing', ...more }).map((e) => e.label);
  expect(labels({})).toEqual(['Slow']);
  expect(labels({ state: 'resolved', endedAt: at(11) })).toEqual(['Slow', 'Resolved: Slow']);
  expect(labels({ state: 'lost', endedAt: at(11) })).toEqual(['Slow', 'No more news: Slow']);
});
