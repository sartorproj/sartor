import { MINUS, isFiniteNumber } from './format';
import { parseQuantity } from './quantity';

/** CPU in cores, memory in bytes. */
export type Resource = 'cpu' | 'memory';

export const MIB = 2 ** 20;
export const GIB = 2 ** 30;
const TIB = 2 ** 40;

export type MemoryUnit = 'Mi' | 'Gi' | 'Ti';
const MEMORY_UNIT_BYTES: Record<MemoryUnit, number> = { Mi: MIB, Gi: GIB, Ti: TIB };

const trim = (value: number, digits: number) => String(Number(value.toFixed(digits)));
const grouped = new Intl.NumberFormat('en-US', { maximumFractionDigits: 0 });

/** A Kubernetes quantity in base units (cores, bytes); undefined for missing, malformed or negative values. */
export function parseResource(value: string | null | undefined): number | undefined {
  const parsed = parseQuantity(value);
  return parsed !== undefined && parsed >= 0 ? parsed : undefined;
}

/**
 * Cores as millicores, the one CPU unit of the detail page: "39m", "1063m",
 * "12000m"; below 10m one decimal is kept. Zero is "0" so that a missing
 * value can never pass for a measured "0m".
 */
export function formatCpu(cores: number | null | undefined): string {
  if (!isFiniteNumber(cores)) return '';
  if (cores === 0) return '0';
  const sign = cores < 0 ? MINUS : '';
  const millis = Math.abs(cores) * 1000;
  if (millis < 0.05) return `${sign}<0.1m`;
  return `${sign}${millis < 10 ? trim(millis, 1) : Math.round(millis)}m`;
}

/** The unit that reads best for the largest of the values: Mi below 1Gi, Ti from 1Ti, else Gi. */
export function memoryUnitFor(...bytes: Array<number | null | undefined>): MemoryUnit {
  const largest = Math.max(0, ...bytes.filter(isFiniteNumber).map(Math.abs));
  if (largest >= TIB) return 'Ti';
  return largest >= GIB || largest === 0 ? 'Gi' : 'Mi';
}

/** Bytes as "2.86Gi", "512Mi"; pass a unit to format several values alike. */
export function formatMemoryBytes(bytes: number | null | undefined, unit: MemoryUnit = memoryUnitFor(bytes)): string {
  if (!isFiniteNumber(bytes)) return '';
  if (bytes === 0) return '0';
  const scaled = Math.abs(bytes) / MEMORY_UNIT_BYTES[unit];
  const digits = scaled < 10 ? 2 : scaled < 100 ? 1 : 0;
  const text = scaled > 0 && Number(scaled.toFixed(digits)) === 0 ? `<0.01` : trim(scaled, digits);
  return `${bytes < 0 ? MINUS : ''}${text}${unit}`;
}

export function formatResource(resource: Resource, value: number | null | undefined, unit?: MemoryUnit): string {
  return resource === 'cpu' ? formatCpu(value) : formatMemoryBytes(value, unit);
}

/** A signed change: "+250m", "−1.14Gi". */
export function formatResourceChange(resource: Resource, delta: number, unit?: MemoryUnit): string {
  if (delta === 0) return '0';
  const text = formatResource(resource, Math.abs(delta), unit);
  return `${delta < 0 ? MINUS : '+'}${text}`;
}

/** Workload totals read better in whole units: "2 cores", "57.2 GiB". */
export function formatTotal(resource: Resource, value: number): string {
  const sign = value < 0 ? MINUS : '';
  const abs = Math.abs(value);
  if (resource === 'cpu') {
    if (abs < 1) return `${sign}${formatCpu(abs)}`;
    const text = trim(abs, abs < 10 ? 2 : abs < 100 ? 1 : 0);
    return `${sign}${text} ${text === '1' ? 'core' : 'cores'}`;
  }
  const gib = abs / GIB;
  if (gib < 1) return `${sign}${formatMemoryBytes(abs)}`;
  return `${sign}${trim(gib, gib < 10 ? 2 : gib < 100 ? 1 : 0)} GiB`;
}

/** "+2 cores", "−57.2 GiB"; a change too small for a number is "<0.1m", without a sign. */
export function signedTotal(resource: Resource, delta: number): string {
  const text = formatTotal(resource, Math.abs(delta));
  return text.startsWith('<') ? text : `${delta < 0 ? MINUS : '+'}${text}`;
}

/** "−90%", "+12%", "<1%"; undefined when there is no base to compare with. */
export function formatPercentChange(current: number | undefined, recommended: number | undefined): string | undefined {
  if (!isFiniteNumber(current) || !isFiniteNumber(recommended) || current <= 0) return undefined;
  const pct = ((recommended - current) / current) * 100;
  if (pct === 0) return '0%';
  const abs = Math.abs(pct);
  const text = abs < 1 ? '<1' : abs < 10 ? trim(abs, 1) : grouped.format(Math.round(abs));
  return `${pct < 0 ? MINUS : '+'}${text}%`;
}

/** Converts a metrics-endpoint value (cores, MiB) to base units (cores, bytes). */
export function seriesToBase(resource: Resource, value: number): number {
  return resource === 'memory' ? value * MIB : value;
}

/** "10×", "2.5×", "1.12×". */
export function formatRatio(ratio: number): string {
  if (!isFiniteNumber(ratio)) return '';
  return `${trim(ratio, ratio >= 10 ? 0 : ratio >= 3 ? 1 : 2)}×`;
}
