import { describe, expect, test } from 'bun:test';
import { actionChoices, actionText, attempts, auditFilters, fromLocal, localTime, objectPath, objectText, removedMembers, resultOf, uniqueEvents, valueText } from './audit';
import { exportName, readExport, rowReader } from './auditExport';
import { auditEvent } from './v2/testFixtures';

const NOW = Date.parse('2026-01-10T12:00:00Z');
const filters = (query: string, clusters: string[] = []) => auditFilters(new URLSearchParams(query), clusters, NOW);
const set = (o: object) => Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined));

describe('filters in the address', () => {
  test('none, all and unknown ones', () => {
    expect(set(filters('').filters)).toEqual({});
    expect(set(filters('action=policy.*&result=failed&objectType=policy&object=p&actor=ci&namespace=x&operationId=op_1', ['a']).filters)).toEqual({
      cluster: ['a'],
      namespace: ['x'],
      action: 'policy.*',
      result: ['failed'],
      objectType: ['policy'],
      object: 'p',
      actor: 'ci',
      operationId: 'op_1',
    });
  });

  test('times', () => {
    expect(set(filters('range=24h&from=2020-01-01T00:00:00Z').filters)).toEqual({ from: '2026-01-09T12:00:00.000Z' });
    expect(filters('from=2026-01-01T00:00:00Z').range).toBe('custom');
    expect(filters('range=custom&from=nonsense').filters.from).toBeUndefined();
    expect(filters('from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z').error).toContain('before');
    expect(filters('from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z').error).toBeUndefined();
    expect(fromLocal(localTime('2026-07-01T10:30:00.000Z'))).toBe('2026-07-01T10:30:00.000Z');
    expect([localTime(undefined), fromLocal('')]).toEqual(['', '']);
  });

  test('a choice from the address that is not in the list is added to it', () => {
    expect(actionChoices('policy.update').at(-1)).toEqual({ value: 'policy.update', label: 'Changed a policy' });
    expect(actionChoices('policy.*').filter((c) => c.value === 'policy.*')).toHaveLength(1);
  });
});

describe('events', () => {
  test('what a newer server adds is shown as it is', () => {
    expect([actionText('toString'), actionText('moon.landed'), resultOf('unknown').label]).toEqual(['toString', 'moon.landed', 'unknown']);
  });

  test('name and link what they are about', () => {
    const workload = { type: 'workload', cluster: 'a', namespace: 'x', group: 'apps', kind: 'Deployment', name: 'api' };
    expect(objectText(workload)).toBe('x/api (Deployment)');
    expect(objectPath(workload)).toBe('/clusters/a/namespaces/x/workloads/Deployment/api');
    expect(objectPath({ type: 'accessRule', name: 'a/b' })).toBe('/access/a%2Fb');
    expect([objectText({ ...workload, type: 'alert', id: 'alt/1' }), objectPath({ ...workload, type: 'alert', id: 'alt/1' })]).toEqual(['x/api (Deployment)', '/alerts/alt%2F1']);
    expect([objectPath({ type: 'alertRoute', id: 'on-call' }), objectPath({ type: 'integration', id: 'slack' })]).toEqual(['/integrations/routes/on-call', '/integrations/slack']);
    expect(objectPath({ type: 'apiKey', id: 'key_1', name: 'ci' })).toBeUndefined();
    expect([objectText({ type: 'settings' }), objectText({ type: 'apiKey', id: 'key_1' })]).toEqual(['', 'key_1']);
  });

  test('values of changes', () => {
    expect([valueText(undefined), valueText(''), valueText('7d'), valueText(false), valueText(null), valueText(['a'])]).toEqual(['not set', '""', '7d', 'false', 'null', '["a"]']);
  });

  test('repeated refusals', () => {
    expect(attempts(auditEvent({ action: 'access.refused', details: { attempts: 3 } }))).toBe(3);
    expect(attempts(auditEvent({ details: { attempts: 3 } }))).toBe(0);
    expect(removedMembers(auditEvent({ action: 'scim.remove_members', details: { members: 0 } }))).toBe(0);
    expect(removedMembers(auditEvent({ details: { members: 3 } }))).toBeUndefined();
  });

  test('an event on two pages is shown once', () => {
    expect(uniqueEvents([{ items: [auditEvent({ id: '1' }), auditEvent({ id: '2' })] }, { items: [auditEvent({ id: '2' }), auditEvent({ id: '3' })] }]).map((e) => e.id)).toEqual(['1', '2', '3']);
  });
});

/** Sends the text in chunks of a few bytes, and fails at the end if asked to. */
function stream(text: string, breaks = false): ReadableStream<Uint8Array> {
  const bytes = new TextEncoder().encode(text);
  let at = 0;
  return new ReadableStream({
    pull(c) {
      if (at < bytes.length) c.enqueue(bytes.slice(at, (at += 7)));
      else if (breaks) c.error(new TypeError('network error'));
      else c.close();
    },
  });
}

describe('a download', () => {
  const read = async (text: string, format: 'jsonl' | 'csv', breaks = false) => {
    const { blob, ...rest } = await readExport(stream(text, breaks), format, () => {});
    expect(await blob.text()).toBe(text);
    return rest;
  };
  const HEAD = 'id,time,reason\n';

  test('is complete with its last row', async () => {
    expect(await read('{"id":"1"}\n{"id":"ü"}\n{"complete": true, "events": 2}\n', 'jsonl')).toEqual({ complete: true, events: 2 });
    expect(await read(`${HEAD}1,t,\n2,t,"a, ""b""\nc"\ncomplete,2,\n`, 'csv')).toEqual({ complete: true, events: 2 });
    expect(await read('{"complete": true, "events": 0}\n', 'jsonl')).toEqual({ complete: true, events: 0 });
    expect(await read(`${HEAD}complete,0,\n`, 'csv')).toEqual({ complete: true, events: 0 });
  });

  test('is not complete without it, wherever it breaks off', async () => {
    expect(await read('{"id":"1"}\n{"id":"2"}\n', 'jsonl')).toEqual({ complete: false, events: 2 });
    expect(await read('{"id":"1"}\n{"id":', 'jsonl', true)).toEqual({ complete: false, events: 1 });
    expect(await read('{"complete": true, "events": 2', 'jsonl')).toEqual({ complete: false, events: 0 });
    expect(await read('', 'csv', true)).toEqual({ complete: false, events: 0 });
    expect(await read(`${HEAD}1,t,\n`, 'csv')).toEqual({ complete: false, events: 1 });
  });

  test('a line of a quoted field that looks like the last row is none', async () => {
    expect(await read(`${HEAD}1,t,"x\ncomplete,5,\n`, 'csv')).toEqual({ complete: false, events: 0 });
    expect(await read(`${HEAD}1,t,"x\ncomplete,5,\n"\n`, 'csv')).toEqual({ complete: false, events: 1 });
  });

  test('an event cannot pass for the last row', () => {
    const rows = rowReader('jsonl');
    rows.push(new TextEncoder().encode('{"id":"1","details":{"complete":true,"events":1}}\n'));
    expect(rows.complete()).toBeUndefined();
  });

  test('the name of the file says when something is missing', () => {
    expect(exportName('csv', false, new Date(NOW))).toBe('audit-log-2026-01-10T1200Z-incomplete.csv');
    expect(exportName('jsonl', true, new Date(NOW))).toBe('audit-log-2026-01-10T1200Z.jsonl');
  });
});
