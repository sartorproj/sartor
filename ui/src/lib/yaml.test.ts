import { describe, expect, test } from 'bun:test';
import { toYaml, type YamlValue } from './yaml';

const roundTrip = (value: { [key: string]: YamlValue }) => Bun.YAML.parse(toYaml(value));

describe('toYaml', () => {
  test('strings stay strings', () => {
    const values = ['123', '1.5', '0x1f', '1e3', '2026-12-28', '12:30', 'true', 'No', 'y', 'null', '~', '', ' a', 'a: b', 'a #b', 'a:', '- a', '"q"', "it's", 'a\nb', '*x', '&x', '{a}', '@a', '%a', '.5', '-1', '\\d'];
    for (const v of values) expect(roundTrip({ v })).toEqual({ v });
    // Bun follows YAML 1.2, where these are strings anyway; Kubernetes tools can follow 1.1.
    for (const v of ['No', 'y', 'on', '12:30']) expect(toYaml({ v })).toBe(`v: "${v}"\n`);
  });

  test('ordinary values are not quoted', () => {
    expect(toYaml({ name: 'example-api', url: 'http://prometheus.example:9090/x', path: 'apps/a.yaml', count: 3, f: 0.5, b: false })).toBe(
      'name: example-api\nurl: http://prometheus.example:9090/x\npath: apps/a.yaml\ncount: 3\nf: 0.5\nb: false\n',
    );
  });

  test('nests objects and lists, and leaves out what is not set', () => {
    const value = { a: { b: undefined, c: 1 }, l: [1, 'x', { k: 'v', m: { n: [2] } }], e: {}, el: [], gone: undefined, empty: { x: undefined } };
    expect(roundTrip(value)).toEqual({ a: { c: 1 }, l: [1, 'x', { k: 'v', m: { n: [2] } }], e: {}, el: [], empty: {} });
  });
});
