import type { VerifiedSavingsReport } from '@/lib/api';
import { formatCompactAmount } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import type { Schemas } from '@/lib/v2/client';

export interface SavingText {
  /** Without a sign; `less` says what it means. */
  value: string;
  unit: string;
  less: boolean;
  /** The memory, when it goes the other way than the CPU. */
  but?: string;
  /** Nothing changes. */
  none: boolean;
}

/** In money where there are prices, or else in cores and GiB. */
function savingText(cores: number, gib: number, perMonth: number | undefined, currency: string | undefined): SavingText {
  const none = cores === 0 && gib === 0;
  if (perMonth !== undefined) return { value: formatMoney(Math.abs(perMonth), currency), unit: 'a month', less: perMonth >= 0, none };
  const less = (cores || gib) >= 0;
  const [value, memory] = [`${formatCompactAmount(Math.abs(cores))} cores`, `${formatCompactAmount(Math.abs(gib))} GiB`];
  if (cores * gib < 0) return { value, unit: '', less, but: `with ${memory} ${less ? 'more' : 'less'} memory`, none };
  return { value, unit: `and ${memory}`, less, none };
}

/** What all open recommendations together would save. */
export const possibleSaving = ({ totals, pricing }: Schemas['Savings']) => savingText(totals.cpu.netCores, totals.memory.netGiB, totals.cost?.netPerMonth, pricing?.currency);

/** What merged changes saved and still save. */
export const verifiedSaving = ({ totals, pricing }: VerifiedSavingsReport) => savingText(totals.cpuCores, totals.memoryGiB, totals.costPerMonth, pricing?.currency);
