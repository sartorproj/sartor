import type { SavingsAmounts } from '@/lib/api';
import { formatSignedCompactAmount } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { savesLess } from '@/lib/scalingTargets';

/** What the totals would be with fixed scaling targets, in place of the ones above it. */
export function ConvertedTotals({ totals, normal, currency }: { totals?: SavingsAmounts; normal?: SavingsAmounts; currency?: string }) {
  if (!totals) return null;
  const { cpu, memory, cost } = totals;
  const more = normal !== undefined && (savesLess(cpu.netCores, normal.cpu.netCores) || savesLess(memory.netGiB, normal.memory.netGiB));
  const extraCost = cost && normal?.cost && savesLess(cost.netPerMonth, normal.cost.netPerMonth) ? normal.cost.netPerMonth - cost.netPerMonth : undefined;
  const value = 'font-mono tabular-nums text-foreground';
  return (
    <p className="border-b border-border px-4 py-2.5 text-13 text-muted-foreground">
      With every convertible scaling target of these workloads converted, the net change would be{' '}
      <span className={value}>{formatSignedCompactAmount(-cpu.netCores)} cores</span> and <span className={value}>{formatSignedCompactAmount(-memory.netGiB)} GiB</span>
      {cost &&
        (extraCost === undefined ? (
          <>
            , net savings of <span className={value}>{formatMoney(cost.netPerMonth, currency)}</span> a month
          </>
        ) : (
          <>
            , which costs <span className={value}>{formatMoney(extraCost, currency)}</span> a month more than the recommendations
          </>
        ))}
      . This replaces the numbers above and isn’t added to them.
      {more && ' Converting requests more, but pods aren’t added earlier than now. With the recommendations they are, and what these pods request isn’t counted here.'}
    </p>
  );
}
