import { AlertCircle, CheckCircle, Pause } from 'lucide-react';
import { notReadyCause, type TailoringSummary } from '@/lib/api';
import { Pill } from './ops';

function StatusBadge({ tailoring }: { tailoring: TailoringSummary }) {
  if (tailoring.paused) {
    return (
      <Pill tone="warn">
        <Pause />
        Paused
      </Pill>
    );
  }
  if (tailoring.readyCondition === 'True') {
    return (
      <Pill tone="good">
        <CheckCircle />
        Ready
      </Pill>
    );
  }
  return (
    <Pill tone="bad">
      <AlertCircle />
      Not Ready
    </Pill>
  );
}

/** The Status cell: paused, ready or not, and why it is not ready when the server says so. */
export function TailoringStatusCell({ tailoring }: { tailoring: TailoringSummary }) {
  const cause = notReadyCause(tailoring);
  return (
    <div className="space-y-1">
      <StatusBadge tailoring={tailoring} />
      {cause && (
        <div
          title={cause.message ?? cause.reason}
          tabIndex={cause.message ? 0 : undefined}
          className="max-w-[12rem] cursor-help truncate text-xs text-bad"
        >
          {cause.reason}
          {cause.message && <span className="sr-only">: {cause.message}</span>}
        </div>
      )}
    </div>
  );
}
