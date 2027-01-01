import type { HTMLAttributes } from 'react';
import { cn } from '@/lib/utils';
import { StatStrip } from '../ops';

/** A StatStrip in columns, in which no remark is cut off: there is no way to read the rest on a touch screen. */
export function Tiles({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return (
    <StatStrip
      className={cn(
        'grid grid-cols-2 divide-x-0 overflow-hidden sm:grid-cols-3 xl:grid-flow-col xl:auto-cols-fr xl:grid-cols-none',
        '[&>*]:-ml-px [&>*]:-mt-px [&>*]:min-w-0 [&>*]:border-l [&>*]:border-t [&>*]:border-border max-sm:[&>*]:px-4 [&_div.truncate]:whitespace-normal',
        className,
      )}
      {...props}
    />
  );
}
