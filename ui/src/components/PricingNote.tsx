import { Info } from 'lucide-react';
import type { SavingsPricing } from '@/lib/api';
import { isPriced, priceSourceText, unitPriceText } from '@/lib/pricing';
import { cn } from '@/lib/utils';

/** Which prices the cost figures use, and the server's note on a missing or replaced one. */
export function PricingNote({ pricing, className }: { pricing?: SavingsPricing; className?: string }) {
  const priced = isPriced(pricing);
  if (!pricing || (!priced && !pricing.note)) return null;
  return (
    <div className={cn('space-y-1 text-xs text-muted-foreground', className)}>
      {priced && (
        <p>
          {priceSourceText(pricing)}: {unitPriceText(pricing)}. A month is 730 hours.
          {!pricing.currency && ' The source states no currency, so none is shown.'}
        </p>
      )}
      {pricing.note && (
        <p className="flex items-start gap-1.5 text-warn [overflow-wrap:anywhere]">
          <Info aria-hidden className="mt-px h-3.5 w-3.5 shrink-0" />
          <span>Pricing: {pricing.note}</span>
        </p>
      )}
    </div>
  );
}
