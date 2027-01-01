import { useState } from 'react';
import { ClusterChangeRow, GapRow, PromotionRow, SartorChangeRow } from '@/components/recorded/ChangeRows';
import { Facts, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { EventList, Timeline } from '@/components/Timeline';
import { Button } from '@/components/ui/button';
import { evidenceNote, fixValues, type EvidencePart } from '@/lib/alerts';
import { causeView, changedBefore, evidenceRows, evidenceSpan, evidenceStart, usageLines, type UsageLine } from '@/lib/evidence';
import { PROMOTIONS_LIMITED } from '@/lib/recorded';
import { formatCpu, formatMemoryBytes, GIB } from '@/lib/resourceUnits';
import { eventTime, timelineEntries } from '@/lib/timeline';
import type { Schemas } from '@/lib/v2/client';
import { Filter } from './Filter';

type Cause = Schemas['AlertCause'];
type Evidence = Schemas['AlertEvidence'];

const RESOURCES = { memory: 'Memory', cpu: 'CPU' } as const;
const lineKey = (l: UsageLine) => `${l.resource}/${l.container}`;
const lineName = (l: UsageLine) => `${RESOURCES[l.resource]} of ${l.container}`;

function Incomplete({ part, what }: { part: EvidencePart; what: string }) {
  const note = evidenceNote(part);
  if (!note) return null;
  return <State kind={note.kind} title={`${what}: ${/^Sartor/.test(note.title) ? note.title : note.title.charAt(0).toLowerCase() + note.title.slice(1)}`} className="border-t border-border">{part.message}</State>;
}

const sentenceOf = (text: string) => (/[.!?…]$/.test(text) ? text : `${text}.`);

function Points({ title, items }: { title: string; items: string[] }) {
  if (items.length === 0) return null;
  return (
    <div>
      <h3 className="text-13 font-medium text-muted-foreground">{title}</h3>
      <ul className="mt-1 grid list-disc gap-1 pl-5">{items.map((item, i) => <li key={i}>{sentenceOf(item)}</li>)}</ul>
    </div>
  );
}

/** What fixed rules of the server make of the evidence. It is a hint, so what speaks for it and what couldn't be looked at stand next to it. */
export function CausePanel({ cause }: { cause: Cause }) {
  return (
    <Panel title={causeView(cause).title} note={cause.confidence === 'unknown' ? undefined : "From fixed rules, and never certain"}>
      <div className="grid max-w-[80ch] gap-3 [overflow-wrap:anywhere]">
        <p className={cause.confidence === 'unknown' ? undefined : 'font-medium'}>{sentenceOf(cause.summary)}</p>
        <Points title="Why" items={cause.reasons} />
        <Points title="Sartor couldn't look at everything, so there can be another cause" items={cause.missing} />
      </div>
    </Panel>
  );
}

/** What happened around the start of the alert, on one axis with the usage. */
export function WhatHappened({ alert, evidence, now }: { alert: Schemas['AlertDetail']; evidence?: Evidence; now: number }) {
  const [picked, setPicked] = useState('');
  const start = evidenceStart(alert, evidence);
  const span = evidenceSpan(alert, start, now);
  const rows = evidenceRows(alert, evidence, span, start);
  const [value] = fixValues(alert.proposedFix);
  const lines = evidence ? usageLines(evidence, value && { container: value.container, resource: value.label.startsWith('CPU') ? 'cpu' : 'memory' }) : [];
  const line = lines.find((l) => lineKey(l) === picked) ?? lines[0];
  const format = (v: number) => (line?.resource === 'cpu' ? formatCpu(v) : formatMemoryBytes(v * GIB));
  return (
    <Panel
      title="What happened"
      note={lines.length > 1 ? <Filter label="Usage" value={lineKey(line)} options={lines.map((l) => ({ value: lineKey(l), label: lineName(l) }))} onChange={setPicked} /> : `${eventTime(span.from)} to ${eventTime(span.to)}`}
      flush
    >
      <Timeline
        label={`Timeline of ${alert.workload?.name ?? alert.title}`}
        {...span}
        rows={rows}
        chart={line && { label: `${lineName(line)}, busiest pod`, points: line.points, limit: line.limit === undefined ? undefined : [{ time: span.from, value: line.limit }], limitName: 'Limit at the last analysis:', format }}
        focus={start === undefined ? undefined : { time: start, label: 'The alert fired' }}
      />
      {evidence && line === undefined && <Incomplete part={evidence.usage} what="Usage" />}
      {timelineEntries(rows, span.from, span.to).length > 0 && (
        <details className="border-t border-border">
          <summary className="cursor-pointer px-4 py-2.5 font-medium text-primary hover:underline pointer-coarse:py-3">All events as a list</summary>
          <EventList {...span} rows={rows} />
        </details>
      )}
    </Panel>
  );
}

const FIRST = 8;

/** Candidates for a cause, nearest first. That one was near is all that is claimed. */
export function ChangedBefore({ alert, evidence, limited }: { alert: Schemas['AlertDetail']; evidence?: Evidence; limited?: boolean }) {
  const [all, setAll] = useState(false);
  const start = evidenceStart(alert, evidence);
  const items = evidence ? changedBefore(evidence, start) : [];
  const unsure = !!evidence && start === undefined;
  const shown = all ? items : items.slice(0, FIRST);
  const complete = evidence && evidence.changes.status === 'ready' && evidence.sartorChanges.status === 'ready' && !evidence.changes.gaps?.length;
  return (
    <Panel title={unsure ? 'Changed around the alert' : 'Changed before the alert'} note={`${unsure ? 'Newest' : 'Nearest'} first. It doesn't prove the cause.`} flush>
      {!evidence ? (
        <Loading what="what changed" />
      ) : (
        <>
          {items.length > 0 && (
            <ul>
              {shown.map((item, i) => {
                switch (item.kind) {
                  case 'change': return <ClusterChangeRow key={item.change.id} change={item.change} start={start} mark={evidence && item.change.id === evidence.cause.change ? causeView(evidence.cause).mark : undefined} />;
                  case 'sartor': return <SartorChangeRow key={item.change.id} change={item.change} start={start} />;
                  case 'promotion': return <PromotionRow key={item.promotion.id} promotion={item.promotion} start={start} />;
                  default: return <GapRow key={`gap/${i}`} gap={item.gap} />;
                }
              })}
            </ul>
          )}
          {items.length > shown.length && <div className="border-t border-border px-4 py-2.5"><Button variant="outline" size="sm" onClick={() => setAll(true)}>Show all {items.length}</Button></div>}
          {items.length === 0 && complete && unsure && <State kind="notRecorded" title="No changes are listed">{alert.endedAt ? "When the alert started again isn't known, so Sartor looked at the hours around its end." : "The alert fired more than once, and Sartor doesn't say which hours it looked at."} So something can have been changed before.</State>}
          {items.length === 0 && complete && !unsure && <State kind="empty" title="Nothing was changed in the 2 hours before">The agent was watching all the time.</State>}
          <Incomplete part={evidence.changes} what="Changes in the cluster" />
          <Incomplete part={evidence.sartorChanges} what="Changes by Sartor" />
          {!['off', 'notSupported', 'ready'].includes(evidence.promotions.status) && <Incomplete part={evidence.promotions} what="Promotions" />}
          {limited && !['off', 'notSupported'].includes(evidence.promotions.status) && <p className="border-t border-border px-4 py-2.5 text-13 text-muted-foreground">{PROMOTIONS_LIMITED}</p>}
        </>
      )}
    </Panel>
  );
}

const PARTS = [
  ['changes', 'Changes in the cluster'],
  ['usage', 'Usage'],
  ['sizing', 'Requests and limits'],
  ['sartorChanges', 'Changes by Sartor'],
  ['promotions', 'Promotions'],
  ['logs', 'Logs'],
] as const;

/** Which parts Sartor could add, and why others are missing. */
export function EvidenceParts({ evidence }: { evidence: Evidence }) {
  return (
    <Panel title="What Sartor added to this alert" flush>
      <Facts
        layout="rows"
        facts={PARTS.map(([key, label]) => {
          const part = evidence[key];
          const note = evidenceNote(part);
          return { label, value: note ? note.row : 'Complete', // The panels of the others say it in full.
            note: key === 'sizing' && note ? part.message : undefined };
        })}
      />
    </Panel>
  );
}
