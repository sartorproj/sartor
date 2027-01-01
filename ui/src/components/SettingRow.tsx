import type { ReactNode } from 'react';

/** A row of a panel, in two lines where the panel is narrow: what it is, what is known about it, and its state or value at the right. */
export function SettingRow({ name, children, value }: { name: ReactNode; children?: ReactNode; value?: ReactNode }) {
  return (
    <li className="grid min-h-10 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 border-t border-border px-4 py-2 @md:grid-cols-[12rem_minmax(0,1fr)_auto]">
      <span className="font-medium [overflow-wrap:anywhere]">{name}</span>
      {children && <div className="col-span-2 row-start-2 min-w-0 text-13 text-muted-foreground [overflow-wrap:anywhere] @md:col-span-1 @md:row-start-auto">{children}</div>}
      {value && <div className="col-start-2 row-start-1 max-w-64 text-right [overflow-wrap:anywhere] @md:col-start-3">{value}</div>}
    </li>
  );
}
