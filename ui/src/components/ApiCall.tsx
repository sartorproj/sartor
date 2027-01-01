import { curl, type ApiRequest } from '@/lib/apiCall';
import { CodeBlock } from './CopyButton';

export interface ApiExample {
  title: string;
  request: ApiRequest;
}

/** What to send to the API for what this UI may not do itself. */
export function ApiCalls({ title, role, calls }: { title: string; /** The role that the key needs. */ role: 'operator' | 'admin'; calls: ApiExample[] }) {
  return (
    <details className="rounded-lg border border-border bg-card px-5 py-3 text-xs text-muted-foreground">
      <summary className="cursor-pointer select-none font-medium hover:text-foreground">{title}</summary>
      <p className="mt-2">
        You can only read here. With an API key that has the role <span className="font-mono text-foreground">{role}</span>, the API does it:
      </p>
      {calls.map((call) => (
        <div key={call.title} className="mt-3">
          <p className="mb-1.5">{call.title}</p>
          <CodeBlock text={curl(call.request)} what={`the command: ${call.title}`} />
        </div>
      ))}
    </details>
  );
}
