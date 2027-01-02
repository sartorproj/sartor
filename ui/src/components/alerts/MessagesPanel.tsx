import { Pill } from '@/components/ops';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { ago, messageView, serviceName } from '@/lib/alerts';
import type { Schemas } from '@/lib/v2/client';

/** The server deletes those that were sent or given up this long ago once their alert is over, and keeps alerts for longer. */
const KEPT = 30 * 24 * 3_600_000;

const WHEN: Record<string, string> = { sent: 'Sent', failed: 'Given up', pending: 'Waiting for' };

/** Who got a message about the alert, or the alert itself. */
export function MessagesPanel({ alert: { messages, openedAt, endedAt }, now }: { alert: Schemas['AlertDetail']; now: number }) {
  return (
    <Panel title="Messages" flush>
      {messages.length === 0 ? (
        endedAt && now - Date.parse(openedAt) > KEPT ? (
          <State kind="empty" title="No messages are kept any more">When an alert is over, Sartor deletes those that are older than 30 days. So it isn't known who got one.</State>
        ) : (
          <State kind="empty" title="No message yet">It can take a moment. It can also be that no route and no default channel is for this alert, or that no service for messages or for forwarding is connected.</State>
        )
      ) : (
        <ul>
          {messages.map((m, i) => {
            const view = messageView(m.state);
            const when = ago(m.at, now);
            return (
              <li key={i} className="border-t border-border px-4 py-2.5 [overflow-wrap:anywhere]">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="font-medium">{serviceName(m.integration)}{m.destination && `, ${m.destination}`}</span>
                  <Pill tone={view.tone}>{view.label}</Pill>
                </div>
                <time dateTime={m.at} className="text-13 text-muted-foreground">{WHEN[m.state] ?? m.state} {m.state === 'pending' ? when.replace(/ ago$/, '') : when}</time>
                {m.error && <p className="mt-0.5 text-13 text-bad">{m.error}</p>}
              </li>
            );
          })}
        </ul>
      )}
    </Panel>
  );
}
