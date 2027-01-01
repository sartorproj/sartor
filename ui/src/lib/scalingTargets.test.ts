import { describe, expect, test } from 'bun:test';
import { isConvertible, scalingTargetsView } from './scalingTargets';
import type { ContainerResources } from './tailoringDetail';
import type { Schemas } from './v2/client';
import { autoscaling, scalingTarget, workload } from './v2/testFixtures';

const container = (name: string): ContainerResources => ({
  name,
  current: { cpuRequest: 1, cpuLimit: 2, memoryRequest: 2 ** 30 },
  recommended: { cpuRequest: 0.7, memoryRequest: 2 ** 29 },
  p95: {},
  p99: {},
});

const view = (over: Partial<Schemas['Autoscaling']> = {}, w: Partial<Schemas['Workload']> = {}) => scalingTargetsView(workload({ autoscaling: autoscaling(over), ...w }), [container('app')])!;
const target = (over: Partial<Schemas['AutoscalingTarget']>) => view({ targets: [scalingTarget(over)] }).targets[0];

test('nothing to show when nothing scales on CPU or memory, or before the first analysis', () => {
  expect(scalingTargetsView(workload(), [])).toBeUndefined();
  expect(scalingTargetsView(workload({ autoscaling: autoscaling({ targets: [] }) }), [])).toBeUndefined();
  expect(isConvertible(undefined)).toBe(false);
});

describe('targets', () => {
  test('a percentage, what it refers to and the fixed value', () => {
    expect(target({})).toMatchObject({ autoscaler: 'HPA example-api', before: '70%', base: 'of 1000m', after: '700m per pod', state: { label: 'Can be converted', tone: 'good' }, reason: undefined });
  });

  test('a target of one container, in memory, of a ScaledObject', () => {
    expect(target({ autoscaler: { kind: 'ScaledObject', name: 'worker' }, container: 'app', resource: 'memory', requestBase: '2Gi', after: { averageValue: '1536Mi' } })).toMatchObject({
      autoscaler: 'KEDA ScaledObject worker',
      container: 'app',
      base: 'of 2Gi',
      after: '1.5Gi per container',
    });
  });

  test('a fixed value has no percentage and no other value', () => {
    expect(target({ before: { averageValue: '700m' }, after: undefined, requestBase: undefined, state: 'fixed' })).toMatchObject({ before: '700m per pod', base: undefined, after: undefined, state: { label: 'Fixed value already' } });
  });

  test('the message explains a target, or else its reason', () => {
    expect(target({ state: 'notConvertible', reason: 'VPAActive' }).reason).toBe('A VPA changes the requests of this workload.');
    expect(target({ state: 'notConvertible', reason: 'ContainerWithoutRequest', message: 'Container proxy has no cpu request' }).reason).toBe('Container proxy has no cpu request');
  });

  test('a target that keeps its percentage shows no other value', () => {
    expect(target({ state: 'notConvertible', reason: 'LimitTooLow' })).toMatchObject({ after: undefined, state: { label: 'Can’t be converted' } });
    expect(target({ state: 'notConvertible', reason: 'NotLowered' })).toMatchObject({ after: undefined, state: { label: 'No need to convert' } });
  });

  test('an unknown reason is shown with its message, or as sent', () => {
    expect(target({ state: 'waiting', reason: 'SomethingNew', message: 'Something new is going on' }).reason).toBe('Something new is going on');
    expect(target({ state: 'waiting', reason: 'toString' }).reason).toBe('toString');
  });

  test('survives states, kinds and values it does not know', () => {
    const t = target({ state: 'later' as 'fixed', autoscaler: { kind: 'OtherScaler', name: 'x' }, before: {}, after: {} });
    expect(t).toMatchObject({ state: { label: 'later', tone: 'neutral' }, autoscaler: 'OtherScaler x', before: 'Not known', after: undefined });
  });
});

test('the values with the conversion, next to those without it', () => {
  const { values } = view({ containers: [{ name: 'app', recommended: { requests: { cpu: '250m' }, limits: { cpu: '900m' } } }, { name: 'other', recommended: { requests: { cpu: '10m' } } }] });
  expect(values).toEqual([
    { key: 'app/cpuRequest', container: 'app', label: 'CPU request', current: '1000m', recommended: '700m', converted: '250m' },
    { key: 'app/cpuLimit', container: 'app', label: 'CPU limit', current: '2000m', recommended: 'Not set', converted: '900m' },
    { key: 'other/cpuRequest', container: 'other', label: 'CPU request', current: '—', recommended: '—', converted: '10m' },
  ]);
});

describe('savings', () => {
  test('are the change of the requests, with that of the recommendation next to it and not added', () => {
    const v = view({ savings: { replicas: 2, cpuCores: 1.5, memoryGiB: 0 } });
    expect(v.replicas).toBe(2);
    expect(v.savings).toEqual([
      { resource: 'cpu', converted: '−1.5 cores', lower: true, recommended: '−1 core', extra: undefined },
      { resource: 'memory', converted: 'no change', lower: false, recommended: '−1 GiB', extra: '+1 GiB' },
    ]);
  });

  test('can be less than with the recommendation', () => {
    expect(view({ savings: { replicas: 2, cpuCores: 0.6 } }).savings[0]).toMatchObject({ converted: '−600m', recommended: '−1 core', extra: '+400m' });
  });

  test('stand alone when the workload is not in the totals', () => {
    expect(view({}, { savings: { included: false } }).savings[0].recommended).toBeUndefined();
  });

  test('have a cost only with a price', () => {
    const cost = (netPerMonth: number) => ({ reclaimablePerHour: 0, increasePerHour: 0, netPerHour: 0, reclaimablePerMonth: 0, increasePerMonth: 0, netPerMonth });
    const priced = workload({ autoscaling: autoscaling({ savings: { replicas: 2, cpuCores: 1.5, cost: cost(48) } }) });
    expect(scalingTargetsView({ ...priced, savings: { ...priced.savings, cost: cost(32) }, pricing: { currency: 'EUR' } }, [])?.cost).toEqual({ converted: '€48', recommended: '€32' });
    expect(scalingTargetsView({ ...priced, savings: { ...priced.savings, cost: cost(60) }, pricing: { currency: 'EUR' } }, [])?.cost?.extra).toBe('+€12');
    expect(view().cost).toBeUndefined();
  });

  test('are left out when the server has none', () => {
    expect(view({ savings: undefined })).toMatchObject({ savings: [], replicas: undefined });
  });
});

test('one convertible target is enough', () => {
  expect(isConvertible(autoscaling({ targets: [scalingTarget({ state: 'fixed' }), scalingTarget({})] }))).toBe(true);
  expect(isConvertible(autoscaling({ targets: [scalingTarget({ state: 'waiting' })] }))).toBe(false);
});
