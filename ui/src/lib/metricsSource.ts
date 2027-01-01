import { asRecord, type AtelierSummary, type ClusterMetrics } from './api';

export interface MetricsSourceView {
  /** "Prometheus", "ClickHouse", or the type a newer server sent. */
  label: string;
  url?: string;
  /** Undefined while nobody knows. */
  connected?: boolean;
  /** Why the last connection check failed; undefined when connected, before the first check and on older servers. */
  problem?: string;
  /** What the built-in ClickHouse queries read. */
  preset?: string;
  /** `server` or `agents`; undefined when a controller checks, and on older servers. */
  checkedBy?: string;
  checkedAt?: string;
  /** How it is in each cluster with an agent. */
  clusters?: ClusterMetrics[];
}

const TYPE_LABELS: Record<string, string> = { prometheus: 'Prometheus', clickhouse: 'ClickHouse' };

export const PRESET_LABELS: Record<string, string> = {
  otel: 'OpenTelemetry metric names',
  'prometheus-names': 'Prometheus metric names',
  signoz: 'SigNoz tables',
};

const lookup = (labels: Record<string, string>, key: string) => (Object.hasOwn(labels, key) ? labels[key] : key);
const text = (value: unknown) => (typeof value === 'string' && value.trim() ? value.trim() : undefined);

/** The metrics backend in use; servers without metricsSource only know Prometheus. */
export function metricsSource(atelier: AtelierSummary): MetricsSourceView {
  const source = asRecord(atelier.metricsSource);
  const type = text(source.type);
  if (!type) return { label: TYPE_LABELS.prometheus, url: text(atelier.prometheusUrl), connected: atelier.prometheusConnected };
  const preset = text(source.preset);
  const connected = typeof source.connected === 'boolean' ? source.connected : undefined;
  return {
    label: lookup(TYPE_LABELS, type),
    url: text(source.url),
    connected,
    problem: connected ? undefined : text(source.message),
    preset: preset && lookup(PRESET_LABELS, preset),
    checkedBy: text(source.checkedBy),
    checkedAt: text(source.checkedAt),
    clusters: atelier.metricsSource?.clusters,
  };
}
