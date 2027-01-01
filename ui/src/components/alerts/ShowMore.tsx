import { Button } from '@/components/ui/button';
import { formatCount } from '@/lib/format';

/** The end of a list that is read page by page. */
export function ShowMore({ shown, total, loading, onClick }: { shown: number; total?: number; loading: boolean; onClick: () => void }) {
  return (
    <div className="flex flex-wrap items-center gap-3 border-t border-border px-4 py-2.5">
      <Button variant="outline" size="sm" disabled={loading} onClick={onClick}>
        {loading ? 'Loading…' : 'Show more'}
      </Button>
      <span role="status" className="text-13 text-muted-foreground">
        {total === undefined ? `${formatCount(shown)} shown` : `${formatCount(shown)} of ${formatCount(total)} shown`}
      </span>
    </div>
  );
}
