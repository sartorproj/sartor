import type { GitOpsOwnerView, GitOpsView } from '@/lib/gitops';
import { NO_OWNER } from '@/lib/gitops';
import { WarningList } from './detail/primitives';
import { Eyebrow, Pill } from './ops';

/** Which GitOps tool deploys the workload, for the list; the reasons to doubt a merge are in the tooltip. */
export function GitOpsCell({ view }: { view: GitOpsView | undefined }) {
  if (!view) {
    return (
      <span className="whitespace-nowrap text-xs text-muted-foreground" title="Sartor did not check which GitOps tool deploys this workload">
        Not checked
      </span>
    );
  }
  // "None found" already says this one.
  const warnings = view.warnings.filter((w) => w.reason !== NO_OWNER);
  const messages = warnings.map((w) => w.message ?? w.title).join('\n');
  return (
    <div className="max-w-[11rem] space-y-1">
      {view.owners.length === 0 && (
        <span className="whitespace-nowrap text-muted-foreground" title={view.warnings.find((w) => w.reason === NO_OWNER)?.message}>
          None found
        </span>
      )}
      {view.owners.map((o, i) => (
        <div key={i} className="flex items-center gap-1.5" title={`${o.kind} ${o.name}`.trim()}>
          <Pill>{o.tool}</Pill>
          <span className="truncate font-mono text-xs text-muted-foreground">{o.name}</span>
        </div>
      ))}
      {warnings.length > 0 && (
        <div title={messages} tabIndex={0} className="cursor-help truncate text-xs text-warn">
          {warnings[0].title}
          {warnings.length > 1 && ` +${warnings.length - 1}`}
          <span className="sr-only">: {messages}</span>
        </div>
      )}
    </div>
  );
}

function Owner({ owner: o }: { owner: GitOpsOwnerView }) {
  return (
    <span className="flex min-w-0 max-w-full flex-wrap items-center gap-1.5">
      <Pill>{o.tool}</Pill>
      <span className="min-w-0 [overflow-wrap:anywhere]">
        {o.kind} <span className="font-mono text-foreground">{o.name}</span>
      </span>
      {o.suspended && <Pill tone="warn">Suspended</Pill>}
      {/* Ready is from before it was suspended. */}
      {o.ready === true && !o.suspended && <Pill tone="good">Ready</Pill>}
      {o.ready === false && <Pill tone="bad">Not ready</Pill>}
    </span>
  );
}

/** Which GitOps tool deploys the workload and why a merge may not reach it, for the page of a Tailoring. */
export function DeployedBy({ view }: { view: GitOpsView | undefined }) {
  return (
    <section aria-label="Deployed by" className="space-y-2 rounded-lg border border-border bg-card px-5 py-3 text-13 text-muted-foreground">
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5">
        <Eyebrow>Deployed by</Eyebrow>
        {!view ? (
          <span>
            Not checked
            <span className="text-muted-foreground"> · Sartor looks for Flux and Argo CD at each analysis, but not in metrics-only mode or in older versions.</span>
          </span>
        ) : view.owners.length === 0 ? (
          <span>None found</span>
        ) : (
          view.owners.map((o, i) => <Owner key={i} owner={o} />)
        )}
      </div>
      {view && (
        <WarningList
          warnings={view.warnings.map((w, i) => ({ key: `${w.reason}-${i}`, title: w.title, detail: w.message ? `: ${w.message}` : '', severe: false }))}
        />
      )}
      {view?.note && <p className="text-xs text-muted-foreground [overflow-wrap:anywhere]">{view.note}</p>}
    </section>
  );
}
