import { describe, expect, test } from 'bun:test';
import {
  DEFAULT_VIEW_STATE,
  activeFilterCount,
  hasActiveFilters,
  lastPageOffset,
  parseWorkloadViewState,
  serializeWorkloadViewState,
  toggleValue,
  withFilters,
  withSort,
  type WorkloadViewState,
} from './workloadQuery';

const parse = (query: string) => parseWorkloadViewState(new URLSearchParams(query));

describe('parseWorkloadViewState', () => {
  test('an empty URL is the default view', () => {
    expect(parse('')).toEqual({ state: DEFAULT_VIEW_STATE, invalid: [] });
  });

  test('reads every filter, sort and page parameter', () => {
    const { state, invalid } = parse(
      'cluster=example-cluster-a&cluster=example-cluster-b&namespace=example-namespace&kind=StatefulSet' +
        '&direction=under,mixed&autoscalerKind=HPA&autoscalerKind=none&conflicts=true&included=false&convertible=true' +
        '&search=example-app&sort=workloadName&order=asc&limit=100&offset=200',
    );
    expect(invalid).toEqual([]);
    expect(state).toEqual({
      clusters: ['example-cluster-a', 'example-cluster-b'],
      namespaces: ['example-namespace'],
      kinds: ['StatefulSet'],
      directions: ['under', 'mixed'],
      autoscalers: ['HPA', 'none'],
      conflicts: true,
      included: false,
      convertible: true,
      search: 'example-app',
      sort: 'workloadName',
      order: 'asc',
      limit: 100,
      offset: 200,
    });
  });

  test('canonicalizes the case of enums and sort keys and drops duplicates', () => {
    const { state, invalid } = parse('direction=OVER&direction=over&autoscalerKind=keda&sort=CPU.NETPERCENT&order=DESC&conflicts=TRUE');
    expect(invalid).toEqual([]);
    expect(state.directions).toEqual(['over']);
    expect(state.autoscalers).toEqual(['KEDA']);
    expect(state.sort).toBe('cpu.netPercent');
    expect(state.order).toBe('desc');
    expect(state.conflicts).toBe(true);
  });

  test('drops values the server would reject and names their parameters', () => {
    const { state, invalid } = parse(
      'namespace=Bad_NS&namespace=example-namespace&kind=1x&direction=sideways&autoscalerKind=CronHPA' +
        '&conflicts=maybe&included=1&sort=cost.netPerHour&order=up&limit=0&offset=-1',
    );
    expect(invalid.sort()).toEqual(['autoscalerKind', 'conflicts', 'direction', 'included', 'kind', 'limit', 'namespace', 'offset', 'order', 'sort']);
    expect(state.namespaces).toEqual(['example-namespace']);
    expect(state.kinds).toEqual([]);
    expect(state.conflicts).toBeUndefined();
    expect(state.sort).toBe(DEFAULT_VIEW_STATE.sort);
    expect(state.limit).toBe(50);
    expect(state.offset).toBe(0);
  });

  test.each(['limit=501', 'limit=abc', 'limit=1.5', 'offset=99999999999', 'offset=1e3', 'limit=50&limit=60'])('rejects %s', (q) => {
    expect(parse(q).invalid.length).toBeGreaterThan(0);
  });

  test('a search over 253 characters is dropped', () => {
    const { state, invalid } = parse(`search=${'x'.repeat(254)}`);
    expect(state.search).toBe('');
    expect(invalid).toEqual(['search']);
  });

  test('a sort without an order uses the column default', () => {
    expect(parse('sort=workloadName').state.order).toBe('asc');
    expect(parse('sort=replicas').state.order).toBe('desc');
  });

  test('ignores unknown parameters and empty values', () => {
    expect(parse('foo=bar&cluster=&namespace=,,&conflicts=').state).toEqual(DEFAULT_VIEW_STATE);
  });
});

describe('serializeWorkloadViewState', () => {
  test('the default view has an empty query', () => {
    expect(serializeWorkloadViewState(DEFAULT_VIEW_STATE).toString()).toBe('');
  });

  test('round-trips through the URL', () => {
    const state: WorkloadViewState = {
      ...DEFAULT_VIEW_STATE,
      clusters: ['example-cluster-a'],
      kinds: ['Deployment'],
      directions: ['over'],
      autoscalers: ['VPA'],
      included: true,
      search: 'example app',
      sort: 'memory.netGiB',
      order: 'asc',
      convertible: false,
      limit: 25,
      offset: 75,
    };
    const query = serializeWorkloadViewState(state);
    expect(parseWorkloadViewState(new URLSearchParams(query.toString()))).toEqual({ state, invalid: [] });
  });
});

describe('state changes', () => {
  test('a filter change goes back to the first page', () => {
    const state = withFilters({ ...DEFAULT_VIEW_STATE, offset: 100 }, { clusters: ['example-cluster-a'] });
    expect(state.offset).toBe(0);
    expect(hasActiveFilters(state)).toBe(true);
    expect(activeFilterCount({ ...state, conflicts: false, convertible: true, search: 'x' })).toBe(4);
  });

  test('sorting flips the order of the same column and starts a new one with its default', () => {
    const byName = withSort(DEFAULT_VIEW_STATE, 'workloadName');
    expect([byName.sort, byName.order]).toEqual(['workloadName', 'asc']);
    expect(withSort(byName, 'workloadName').order).toBe('desc');
    expect(withSort(byName, 'replicas').order).toBe('desc');
    expect(withSort(DEFAULT_VIEW_STATE, 'cpu.netCores').order).toBe('asc');
  });

  test('toggleValue adds and removes', () => {
    expect(toggleValue(['a'], 'b')).toEqual(['a', 'b']);
    expect(toggleValue(['a', 'b'], 'a')).toEqual(['b']);
  });

  test('lastPageOffset', () => {
    expect(lastPageOffset(0, 50)).toBe(0);
    expect(lastPageOffset(50, 50)).toBe(0);
    expect(lastPageOffset(51, 50)).toBe(50);
    expect(lastPageOffset(171, 25)).toBe(150);
    expect(lastPageOffset(NaN, 50)).toBe(0);
  });
});
