import { describe, expect, test } from 'bun:test';
import type { AtelierSummary } from './api';
import { metricsSource } from './metricsSource';

const base = { prometheusUrl: 'http://prometheus:9090', prometheusConnected: true } as AtelierSummary;

describe('metricsSource', () => {
  test('a server without the field has Prometheus', () => {
    expect(metricsSource(base)).toEqual({ label: 'Prometheus', url: 'http://prometheus:9090', connected: true });
    expect(metricsSource({ ...base, prometheusConnected: false }).connected).toBe(false);
  });

  test('ClickHouse does not take the state of Prometheus', () => {
    const view = metricsSource({ ...base, metricsSource: { type: 'clickhouse', url: 'http://clickhouse:8123', connected: false, preset: 'otel' } });
    expect(view).toEqual({ label: 'ClickHouse', url: 'http://clickhouse:8123', connected: false, preset: 'OpenTelemetry metric names' });
  });

  test('what nobody knows is not "not connected"', () => {
    expect(metricsSource({ ...base, metricsSource: { type: 'prometheus', url: 'x', checkedBy: 'server' } })).toMatchObject({ connected: undefined, checkedBy: 'server' });
  });

  test('tells why the connection check failed', () => {
    const source = { type: 'clickhouse', url: 'http://clickhouse:8123', connected: false, message: ' Failed to connect to ClickHouse ' };
    expect(metricsSource({ ...base, metricsSource: source }).problem).toBe('Failed to connect to ClickHouse');
    expect(metricsSource({ ...base, metricsSource: { ...source, connected: true } }).problem).toBeUndefined();
    expect(metricsSource({ ...base, metricsSource: { ...source, message: undefined } }).problem).toBeUndefined();
  });

  test('shows types and presets it does not know as they are', () => {
    const view = metricsSource({ ...base, metricsSource: { type: 'other', url: '', connected: true, preset: 'newer' } });
    expect(view).toEqual({ label: 'other', url: undefined, connected: true, preset: 'newer' });
  });
});
