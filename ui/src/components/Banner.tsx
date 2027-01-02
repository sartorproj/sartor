import type { ReactNode } from 'react';
import { AlertTriangle, Info, X } from 'lucide-react';
import { cn } from '@/lib/utils';

export function Banner({ tone = 'info', children, onDismiss }: { tone?: 'info' | 'warn' | 'bad'; children: ReactNode; onDismiss?: () => void }) {
  return (
    <div
      role={tone === 'info' ? 'status' : 'alert'}
      className={cn(
        'flex items-start gap-2 border-b px-5 py-2 text-xs',
        tone === 'bad' && 'border-danger-soft bg-danger-soft text-13 text-danger',
        tone === 'warn' && 'border-warning-soft bg-warning-soft text-warning',
        tone === 'info' && 'border-border bg-sunk text-foreground',
      )}
    >
      {tone === 'info' ? <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" /> : <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />}
      <div className="min-w-0 flex-1 break-words">{children}</div>
      {onDismiss && (
        <button type="button" onClick={onDismiss} aria-label="Dismiss" className="shrink-0 opacity-70 hover:opacity-100">
          <X className="h-3.5 w-3.5" />
        </button>
      )}
    </div>
  );
}
