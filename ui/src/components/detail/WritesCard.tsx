import { useQuery } from '@tanstack/react-query';
import { CircleCheck, CircleSlash, Hourglass } from 'lucide-react';
import { Link } from 'react-router';
import { isInCluster } from '@/lib/applying';
import { waitText } from '@/lib/changePhase';
import { blocksOf, nextText } from '@/lib/effective';
import type { WorkloadRef } from '@/lib/paths';
import type { Schemas } from '@/lib/v2/client';
import { waitingChangesQuery } from '@/lib/v2/queries';
import { Section } from './primitives';
import { SettingSource as Source } from './SettingSource';

function Waiting({ change }: { change: Schemas['Change'] }) {
  const wait = change.waitingFor;
  return (
    <li className="flex items-start gap-2 text-13">
      <Hourglass className="mt-0.5 h-4 w-4 shrink-0 text-info" />
      <span className="min-w-0 [overflow-wrap:anywhere]">
        A change {isInCluster(change) ? "is ready but wasn't applied yet" : 'is ready but has no pull request yet'}. <span className="text-muted-foreground">{wait ? waitText(wait) : 'It comes within a few minutes.'}</span>
        {wait?.until && <span className="text-muted-foreground"> Sartor goes on within a few minutes after {new Date(wait.until).toLocaleString()}.</span>}{' '}
        <Link to={`/changes/${encodeURIComponent(change.id)}`} className="text-primary underline underline-offset-2">
          Show the change
        </Link>
      </span>
    </li>
  );
}

/** Whether Sartor changes the workload and how, and in plain words why not. */
export function WritesCard({ settings, workload, beyond = [] }: { settings: Schemas['EffectiveSettings']; workload: WorkloadRef; beyond?: string[] }) {
  const { writes, tailoring } = settings;
  const { data: waiting = [] } = useQuery(waitingChangesQuery(workload));
  const file = writes.writeBack;
  const inCluster = writes.applyWith === 'agent';
  const change = inCluster ? 'change' : 'pull request';
  return (
    <Section id="pull-requests" title={inCluster ? 'Changes without Git' : 'Pull requests'}>
      <p className="flex items-start gap-2 text-sm font-medium">
        {writes.enabled ? <CircleCheck className="mt-0.5 h-4 w-4 shrink-0 text-good" /> : <CircleSlash className="mt-0.5 h-4 w-4 shrink-0 text-warn" />}
        {inCluster
          ? writes.enabled
            ? writes.automatic
              ? 'The agent applies what Sartor recommends to this workload by itself, and Sartor opens a pull request for Git.'
              : 'The agent applies changes to this workload, once somebody has approved them.'
            : 'The agent applies no changes to this workload.'
          : writes.enabled
            ? 'Sartor opens pull requests for this workload.'
            : 'Sartor opens no pull requests for this workload.'}
      </p>
      {writes.enabled && waiting.length === 0 && <p className="mt-1 pl-6 text-13 text-muted-foreground">{nextText(settings)}</p>}
      {writes.enabled && beyond.length > 0 && (
        <p className="mt-1 pl-6 text-13 text-muted-foreground [overflow-wrap:anywhere]">
          {waiting.length ? 'One' : 'The next'} {change} goes only part of the way to the recommendation: {beyond.join(', ')}.
        </p>
      )}
      {!writes.enabled && writes.blockedBy.length === 0 && <p className="mt-1 pl-6 text-13 text-muted-foreground">The server doesn&apos;t say why.</p>}
      {writes.blockedBy.length > 0 && (
        <ul className="mt-2 space-y-2 pl-6 text-13">
          {blocksOf(writes.blockedBy, !!tailoring).map(({ why, help, ...block }, i) => {
            const message = block.code === 'noTailoring' || why.replace(/\.$/, '') === block.message.replace(/\.$/, '') ? '' : block.message;
            return (
              <li key={`${block.code}-${i}`} className="[overflow-wrap:anywhere]">
                {why || block.message} {help && <span className="text-muted-foreground">{help}</span>}
                <div className="text-xs text-muted-foreground">
                  {why && message}
                  {block.source && (
                    <>
                      {why && message && ' · '}
                      <Source source={block.source} />
                    </>
                  )}
                </div>
              </li>
            );
          })}
        </ul>
      )}
      {writes.enabled && waiting.length > 0 && (
        <ul className="mt-3 space-y-2">
          {waiting.map((c) => (
            <Waiting key={c.id} change={c} />
          ))}
        </ul>
      )}
      {file && (
        <p className="mt-3 text-xs text-muted-foreground [overflow-wrap:anywhere]">
          The file in Git: <span className="font-mono text-foreground">{file.path}</span> in <span className="font-mono text-foreground">{file.repository}</span>
          {file.branch && (
            <>
              , branch <span className="font-mono text-foreground">{file.branch}</span>
            </>
          )}
          {writes.writeBackSource && (
            <>
              {' '}
              (<Source source={writes.writeBackSource} />)
            </>
          )}
          {file.autoscaler && (
            <>
              . The scaling targets are in <span className="font-mono text-foreground">{file.autoscaler.path ?? file.path}</span>
              {file.autoscaler.helmValuePath && (
                <>
                  {' at '}
                  <span className="font-mono text-foreground">{file.autoscaler.helmValuePath}</span>
                </>
              )}
            </>
          )}
        </p>
      )}
    </Section>
  );
}
