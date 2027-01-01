import { AlertCircle } from 'lucide-react';
import { errorMessage } from '@/components/detail/usageQueries';
import { Button } from '@/components/ui/button';

export function ErrorNote({ error, onRetry, what }: { error: unknown; onRetry?: () => void; what: string }) {
  const message = errorMessage(error);
  return (
    <div role="alert" className="flex flex-col items-center gap-3 py-6 text-center text-13">
      <p className="flex items-center gap-2 text-bad [overflow-wrap:anywhere]">
        <AlertCircle className="w-4 h-4 shrink-0" />
        Could not load {what}: {message}
      </p>
      {onRetry && (
        <Button type="button" variant="outline" size="sm" onClick={() => onRetry()}>
          Retry
        </Button>
      )}
    </div>
  );
}
