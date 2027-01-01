import type { SavingsPricing } from './api';
import { DASH, formatCompactAmount, formatUsd, isFiniteNumber, MINUS } from './format';

const CURRENCY_CODE = /^[A-Z]{3}$/;

/**
 * An amount in the currency the prices are in: "$1,664", "€2.40", "$48.9K".
 * Not every price source reports its currency; without one it is a plain
 * number, because a guessed symbol would be wrong for some users.
 */
export function formatMoney(value: number | null | undefined, currency?: string, smallDigits = 2): string {
  if (!isFiniteNumber(value)) return DASH;
  if (!currency) return value !== 0 && Math.abs(value) < 1 ? `${value < 0 ? MINUS : ''}${Math.abs(value).toFixed(smallDigits)}` : formatCompactAmount(value);
  if (!CURRENCY_CODE.test(currency)) return `${formatMoney(value, undefined, smallDigits)} ${currency}`;
  const abs = Math.abs(value);
  if (abs >= 1e15) return currency === 'USD' ? formatUsd(value) : `${formatCompactAmount(value)} ${currency}`;
  const digits = abs === 0 || abs >= 10 ? 0 : abs < 1 ? smallDigits : 2;
  const text = new Intl.NumberFormat('en-US', {
    style: 'currency',
    currency,
    ...(abs >= 1e4 ? { notation: 'compact', maximumFractionDigits: 1 } : { minimumFractionDigits: digits, maximumFractionDigits: digits }),
  }).format(abs);
  return `${value < 0 ? MINUS : ''}${text}`;
}

const PROVIDER_NAMES: Record<string, string> = { aws: 'AWS', azure: 'Azure', gcp: 'Google Cloud' };

function formatPriceDay(day: string): string {
  const date = new Date(day);
  return Number.isNaN(date.getTime()) ? day : date.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric', timeZone: 'UTC' });
}

export const isPriced = (pricing: SavingsPricing | undefined) =>
  pricing?.cpuPricePerCoreHour !== undefined || pricing?.memPricePerGiBHour !== undefined;

/** Where the prices come from, e.g. "AWS on-demand list prices for eu-west-1, read Dec 28, 2026". */
export function priceSourceText({ source, provider, region, asOf }: SavingsPricing): string {
  const day = asOf ? formatPriceDay(asOf) : undefined;
  switch (source) {
    case 'static':
      return [`${provider ? (PROVIDER_NAMES[provider] ?? provider) : 'Cloud'} on-demand list prices${region ? ` for ${region}` : ''}`, day && `read ${day}`].filter(Boolean).join(', ');
    case 'opencost':
      return ['Prices from OpenCost', day && `computed ${day}`].filter(Boolean).join(', ');
    case 'override':
      return 'Prices set in the Atelier';
    default:
      return 'Prices from the Sartor server';
  }
}

/** The prices themselves, e.g. "$0.0390 per core and $0.0044 per GiB an hour"; empty without any. */
export function unitPriceText({ cpuPricePerCoreHour: cpu, memPricePerGiBHour: memory, currency }: SavingsPricing): string {
  const parts = [
    cpu !== undefined && `${formatMoney(cpu, currency, 4)} per core`,
    memory !== undefined && `${formatMoney(memory, currency, 4)} per GiB`,
  ].filter(Boolean);
  return parts.length > 0 ? `${parts.join(' and ')} an hour` : '';
}
