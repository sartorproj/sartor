import type { ReactNode } from 'react';
import { SlidersHorizontal } from 'lucide-react';
import { Button } from './ui/button';
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover';

/**
 * The filters of a list. At most three are always visible; the others are behind a button that says
 * how many of them are in use, so that nothing is hidden without a sign.
 */
export function FilterBar({ children, more, moreActive = 0, onClear, result }: { children: ReactNode; more?: ReactNode; /** How many filters behind the button are set. */ moreActive?: number; /** Left out while no filter is set. */ onClear?: () => void; /** "12 of 51 workloads" */ result?: string }) {
  return (
    <div role="search" className="flex flex-wrap items-center gap-2">
      {children}
      {more && (
        <Popover>
          <PopoverTrigger asChild>
            <Button variant="outline">
              <SlidersHorizontal aria-hidden />
              More filters
              {moreActive > 0 && (
                <span className="rounded-full bg-primary/10 px-1.5 text-xs text-primary">
                  {moreActive}
                  <span className="sr-only"> in use</span>
                </span>
              )}
            </Button>
          </PopoverTrigger>
          <PopoverContent align="start" aria-label="More filters" className="grid gap-3">
            {more}
          </PopoverContent>
        </Popover>
      )}
      {onClear && (
        <Button variant="ghost" onClick={onClear}>
          Clear filters
        </Button>
      )}
      {result && (
        <span role="status" className="ml-auto text-13 text-muted-foreground">
          {result}
        </span>
      )}
    </div>
  );
}
