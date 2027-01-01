import type { ReactNode } from 'react';
import { ExternalLink as Icon } from 'lucide-react';
import { safeURL } from '@/lib/alerts';
import { cn } from '@/lib/utils';

/** A link to an address that another system sent. Without a safe one only the text is there. */
export function ExternalLink({ href, className, children }: { href: string | undefined; className?: string; children: ReactNode }) {
  const url = safeURL(href);
  if (!url) return <span className={className}>{children}</span>;
  return (
    <a href={url} target="_blank" rel="noopener noreferrer" className={cn('text-primary hover:underline', className)}>
      {children}
      <Icon aria-hidden className="ml-1 inline size-3" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}
