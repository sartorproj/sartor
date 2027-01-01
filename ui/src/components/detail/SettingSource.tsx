import { Link } from 'react-router';
import { sourceText } from '@/lib/effective';
import type { Schemas } from '@/lib/v2/client';

/** Where a value comes from, as a link if there is a page for it. */
export function SettingSource({ source }: { source: Schemas['SettingSource'] }) {
  const text = sourceText(source);
  if (source.type !== 'policy' || !source.name) return <>{text}</>;
  return (
    <Link to={`/policies/${encodeURIComponent(source.name)}`} className="text-primary underline underline-offset-2 [overflow-wrap:anywhere]">
      {text}
    </Link>
  );
}
