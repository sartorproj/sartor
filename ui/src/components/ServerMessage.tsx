import { serverText } from '@/lib/serverText';
import { cn } from '@/lib/utils';

/** The whole of a long message, for who asks for it. */
export function AllOfIt({ text }: { text: string }) {
  return (
    <details className="mt-1">
      <summary className="w-fit cursor-pointer text-primary hover:underline">Details</summary>
      <pre tabIndex={0} aria-label="All that the server said" className="mt-1 max-h-60 overflow-auto whitespace-pre-wrap rounded-md border border-border bg-muted p-2 font-mono text-xs text-foreground">
        {text}
      </pre>
    </details>
  );
}

/** What the server said, in few words. */
export function ServerMessage({ text, className }: { text: string; className?: string }) {
  const { short, full } = serverText(text);
  return (
    <div className={cn('min-w-0 [overflow-wrap:anywhere]', className)}>
      {short}
      {full && <AllOfIt text={full} />}
    </div>
  );
}
