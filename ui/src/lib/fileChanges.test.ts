import { describe, expect, test } from 'bun:test';
import { editedFiles, editValue, isCalculated, visible, type FileChange } from './fileChanges';
import type { Schemas } from './v2/client';

const path = 'apps/api.yaml';
const deployment = { kind: 'Deployment', name: 'api' };

function change(approval: Partial<Schemas['ChangeApproval']> = {}, kind = 'Deployment'): Schemas['Change'] {
  return {
    workload: { cluster: 'c', namespace: 'shop', group: 'apps', kind, name: 'api' },
    written: [{ name: 'app', requests: { cpu: '1', memory: '512Mi' } }],
    approval: { path, ...approval },
  } as unknown as Schemas['Change'];
}

const edit = (field: string, to?: string, over: Partial<FileChange> = {}): FileChange => ({ path, field, from: '9', to, ...over });

describe('calculated values', () => {
  const own = 'spec.template.spec.containers[name=app].resources.requests.cpu';

  test('in the manifest of the workload', () => {
    expect(isCalculated(change(), edit(own, '1', { object: deployment }))).toBe(true);
    expect(isCalculated(change(), edit(own, '"1000m"', { object: deployment }))).toBe(true);
    expect(isCalculated(change(), edit(own, '2', { object: deployment }))).toBe(false);
    expect(isCalculated(change(), edit(own, '1', { object: { kind: 'Deployment', name: 'worker' } }))).toBe(false);
    expect(isCalculated(change(), edit(own, '1', { object: deployment, path: 'other.yaml' }))).toBe(false);
    expect(isCalculated(change(), edit(own.replace('name=app', 'name=sidecar'), '1', { object: deployment }))).toBe(false);
    expect(isCalculated(change(), edit(own.replace('requests', 'limits'), '1', { object: deployment }))).toBe(false);
    const patch = { object: { kind: 'Kustomization', name: 'apps' } };
    expect(isCalculated(change(), edit(`spec.patches[0].patch[Deployment/api].${own}`, '1', patch))).toBe(true);
    expect(isCalculated(change(), edit(`spec.patches[0].patch[Deployment/worker].${own}`, '1', patch))).toBe(false);
  });

  test('in Helm values, only at exactly this path', () => {
    const c = change({ helmValuePath: 'api.resources' });
    for (const start of ['', 'spec.values.', 'data["values.yaml"].']) expect(isCalculated(c, edit(`${start}api.resources.requests.cpu`, '1'))).toBe(true);
    expect(isCalculated(c, edit('worker.api.resources.requests.cpu', '1'))).toBe(false);
    expect(isCalculated(c, edit('worker.resources.requests.cpu', '1'))).toBe(false);
    expect(isCalculated(c, edit('api.resources.requests.cpu'))).toBe(false);
  });

  test('of scaling targets', () => {
    const trigger = 'spec.triggers[type=cpu].metadata.value';
    const keda = change({ scalingTargets: [{ kind: 'ScaledObject', name: 'api', resource: 'cpu', from: [{ averageUtilization: 60 }], to: { averageUtilization: 20 } }] });
    const scaled = { object: { kind: 'ScaledObject', name: 'api' }, path: 'scaled.yaml' };
    expect(isCalculated(keda, edit(trigger, '20', scaled))).toBe(true);
    expect(isCalculated(keda, edit(trigger, '"20"', scaled))).toBe(true);
    expect(isCalculated(keda, edit(trigger, '30', scaled))).toBe(false);
    expect(isCalculated(keda, edit('spec.triggers[type=memory].metadata.value', '20', scaled))).toBe(false);
    expect(isCalculated(keda, edit('spec.maxReplicaCount', '20', scaled))).toBe(false);

    const target = 'spec.metrics[type=Resource,name=cpu].resource.target';
    const hpa = change({ scalingTargets: [{ kind: 'HorizontalPodAutoscaler', name: 'api', resource: 'cpu', from: [{ averageUtilization: 70 }], to: { averageValue: '70m' } }] });
    const object = { kind: 'HorizontalPodAutoscaler', name: 'api' };
    expect(isCalculated(hpa, edit(`${target}.averageUtilization`, undefined, { object }))).toBe(true);
    expect(isCalculated(hpa, edit(`${target}.averageValue`, '70m', { object }))).toBe(true);
    expect(isCalculated(hpa, edit(`${target}.type`, 'AverageValue', { object }))).toBe(true);
    expect(isCalculated(hpa, edit(target.replace('name=cpu', 'name=cpu,container=app') + '.averageValue', '70m', { object }))).toBe(false);
  });

  test('of a VerticalPodAutoscaler', () => {
    const c = change({ verticalPodAutoscalers: [{ name: 'api', container: 'app', minAllowed: { cpu: '100m' } }] });
    const object = { kind: 'VerticalPodAutoscaler', name: 'api' };
    const bound = 'spec.resourcePolicy.containerPolicies[containerName=app].minAllowed';
    expect(isCalculated(c, edit(`${bound}.cpu`, '100m', { object }))).toBe(true);
    expect(isCalculated(c, edit(`${bound}.memory`, '512Mi', { object }))).toBe(false);
  });
});

test('what is for another workload never counts as calculated', () => {
  const own = edit('spec.template.spec.containers[name=app].resources.requests.cpu', '100m', { object: deployment });
  const label = (otherObject: FileChange['otherObject']) => editedFiles(change(), [{ ...own, otherObject }])[0].parts[0].edits[0];
  expect(isCalculated(change(), { ...own, otherObject: { name: 'worker' } })).toBe(false);
  expect(label({ kind: 'Deployment', name: 'worker', namespace: 'batch' })).toMatchObject({ follows: true, other: 'Deployment worker in batch' });
  expect(label({})).toMatchObject({ follows: true, other: 'Something without a name' });
  expect(label(undefined).other).toBeUndefined();
});

test('nothing is left out or merged', () => {
  const edits = [edit('a', '1'), edit('a', '1', { path: 'b.yaml' }), edit('a', '1'), edit('b', undefined, { document: 2 }), edit('c', '', { object: deployment })];
  const files = editedFiles(change(), edits);
  expect(files.map((f) => [f.path, f.parts.map((p) => [p.label, p.edits.length])])).toEqual([
    [path, [[undefined, 2], ['document 2', 1], ['Deployment api', 1]]],
    ['b.yaml', [[undefined, 1]]],
  ]);
  expect(files.flatMap((f) => f.parts.flatMap((p) => p.edits)).every((e) => e.follows)).toBe(true);
});

test('characters that cannot be seen or that turn the text around are shown with their code', () => {
  expect(visible('spec.template.spec.containers[name=app].image: "a b", größe 1')).toBe('spec.template.spec.containers[name=app].image: "a b", größe 1');
  expect(visible('a\u202eb\u200bc\u00a0d\u3164e\nf')).toBe('a\\u{202e}b\\u{200b}c\\u{a0}d\\u{3164}e\\nf');
  expect(editValue('1\u200b00m')).toBe('1\\u{200b}00m');
});
