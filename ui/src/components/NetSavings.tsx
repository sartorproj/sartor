import { changeTone, DASH, formatCompactAmount, TONE_TEXT } from '@/lib/format';
import type { SavingsAmounts } from '@/lib/api';
import { formatMoney } from '@/lib/pricing';
import { cn } from '@/lib/utils';

/** Money, CPU and memory each in the colour of its own sign: one can go down while another goes up. */
export function NetSavings({ totals, currency, className }: { totals?: SavingsAmounts; currency?: string; className?: string }) {
  const [cores, gib, money] = [totals?.cpu.netCores, totals?.memory.netGiB, totals?.cost?.netPerMonth];
  const amounts = [
    { value: cores, unit: 'cores' },
    { value: gib, unit: 'GiB' },
  ].filter((a): a is { value: number; unit: string } => a.value !== undefined);
  if (amounts.length === 0) return <span className="text-muted-foreground">{DASH}</span>;
  const tone = (value: number) => TONE_TEXT[changeTone(-value)];
  return (
    <span className={cn('block whitespace-nowrap text-right font-mono tabular-nums', className)}>
      {money !== undefined && <span className={cn('block', tone(money))}>{formatMoney(money, currency)}/month</span>}
      <span className={cn('block', money !== undefined && 'text-xs')}>
        {amounts.map(({ value, unit }, i) => (
          <span key={unit}>
            {i > 0 && <span className="text-muted-foreground">, </span>}
            <span className={tone(value)}>
              {formatCompactAmount(value)} {unit}
            </span>
          </span>
        ))}
      </span>
    </span>
  );
}
