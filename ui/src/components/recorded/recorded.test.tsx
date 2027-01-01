import { expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import type { ClusterChange } from '@/lib/recorded';
import type { Schemas } from '@/lib/v2/client';
import { ClusterChangeRow, GapRow, PromotionRow, StageRow } from './ChangeRows';

const change: ClusterChange = { id: 'c', cluster: 'east', at: '2026-12-30T12:00:00Z', count: 1, type: 'spec', object: { kind: 'Deployment', namespace: 'shop', name: 'cart' }, manager: '<b>helm</b>', message: '<img src=x>', fields: [{ path: 'spec.replicas', before: '1', after: '<i>2</i>' }] };

test('texts of the cluster stay text', () => {
  const html = renderToStaticMarkup(<ClusterChangeRow change={change} start={Date.parse(change.at) + 600_000} />);
  expect(html).toContain('10 min before');
  for (const tag of ['<b>', '<img', '<i>']) expect(html).not.toContain(tag);
});

test('a change that nobody saw happen says so', () => {
  expect(renderToStaticMarkup(<ClusterChangeRow change={{ ...change, backfilled: true }} />)).toContain('Nobody was watching then');
  expect(renderToStaticMarkup(<ClusterChangeRow change={change} />)).not.toContain('Nobody was watching then');
});

test('a gap says from when to when, also with open ends', () => {
  const text = (gap: object) => renderToStaticMarkup(<GapRow gap={{ cluster: 'east', reason: 'off', ...gap }} />);
  expect(text({})).toContain('All the time');
  expect(text({ from: change.at })).toContain('Since ');
  expect(text({ to: change.at })).toContain('Until ');
  expect(text({})).toContain('Not recorded');
  expect(text({ reason: 'somethingNew' })).toContain('Reason: somethingNew.');
});

test('a stage says that a change can be overwritten, not that it is', () => {
  const stage = { cluster: 'east', project: 'cart', name: 'production', writesTo: [{ repository: 'example/deployments', branch: 'main' }], workloads: [] } as unknown as Schemas['PromotionStage'];
  expect(renderToStaticMarkup(<StageRow stage={stage} />)).toContain('can be overwritten');
  expect(renderToStaticMarkup(<StageRow stage={{ ...stage, writesTo: [] }} />)).not.toContain('overwritten');
});

test('fields that stayed the same, and those of a finished rollout, are left out', () => {
  const html = (more: Partial<ClusterChange>) => renderToStaticMarkup(<ClusterChangeRow change={{ ...change, ...more }} />);
  expect(html({ fields: [{ path: 'spec.replicas', before: '0', after: '0' }] })).not.toContain('replicas');
  expect(html({ type: 'rollout', reason: 'Completed', fields: [{ path: 'status.availableReplicas', after: '0' }] })).not.toContain('availableReplicas');
});

test('incomplete stages and promotions say that something may be missing', () => {
  const stage = { cluster: 'east', project: 'cart', name: 'production', workloads: [], incomplete: true } as unknown as Schemas['PromotionStage'];
  const promotion = { id: 'p1', cluster: 'east', project: 'cart', stage: 'production', phase: 'Succeeded', createdAt: change.at, workloads: [], incomplete: true } as unknown as Schemas['Promotion'];
  expect(renderToStaticMarkup(<StageRow stage={stage} />)).toContain('may be missing');
  expect(renderToStaticMarkup(<PromotionRow promotion={promotion} />)).toContain('may be missing');
});
