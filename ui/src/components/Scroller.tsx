import type { HTMLAttributes } from 'react';
import { useOverflow } from '@/lib/useOverflow';
import { cn } from '@/lib/utils';

/** Around something that can be wider than the page. The keyboard can scroll it, too. */
export function Scroller({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div {...useOverflow<HTMLDivElement>()} className={cn('overflow-x-auto focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring', className)} {...props} />;
}
