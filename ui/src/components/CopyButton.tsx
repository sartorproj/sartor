import { useEffect, useState } from 'react';
import { Check, Copy } from 'lucide-react';
import { Button } from './ui/button';

/** Browsers only offer the clipboard to pages with HTTPS or on localhost. */
const canCopy = () => typeof navigator !== 'undefined' && !!navigator.clipboard;

export function CopyButton({ text, what }: { text: string; what: string }) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  useEffect(() => {
    if (state === 'idle') return;
    const timer = setTimeout(() => setState('idle'), 2000);
    return () => clearTimeout(timer);
  }, [state]);
  if (!canCopy()) return null;
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      className="shrink-0"
      aria-label={`Copy ${what}`}
      onClick={() =>
        navigator.clipboard.writeText(text).then(
          () => setState('copied'),
          () => setState('failed'),
        )
      }
    >
      {state === 'copied' ? <Check /> : <Copy />}
      <span aria-live="polite">{state === 'copied' ? 'Copied' : state === 'failed' ? 'Copy it by hand' : 'Copy'}</span>
    </Button>
  );
}

/** Text to copy and run, which scrolls instead of making the page wider. */
export function CodeBlock({ text, what }: { text: string; what: string }) {
  return (
    <div className="min-w-0 rounded-md border border-border bg-panel">
      <div className="flex justify-end px-2 pt-2 empty:hidden">
        <CopyButton text={text} what={what} />
      </div>
      <pre tabIndex={0} aria-label={what} className="max-h-96 overflow-auto p-3 font-mono text-xs leading-5 text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring">
        {text}
      </pre>
    </div>
  );
}
