import { useState } from 'react';
import type { RecommendationExplanation, ValueDerivation } from '@/lib/api';
import { formatResource, parseResource, type Resource } from '@/lib/resourceUnits';
import {
  BASIS_KEY_TEXT,
  RESOURCE_LABELS,
  basesIn,
  explanationFor,
  otherChecks,
  stepViews,
  type StepView,
} from '@/lib/tailoringDetail';
import { BasisTag, CompactSelect, Section, Segmented, WarningList } from './primitives';

const RESOURCE_OPTIONS = [
  { value: 'cpu', label: 'CPU' },
  { value: 'memory', label: 'Memory' },
] as const;

export function StepList({ steps }: { steps: StepView[] }) {
  return (
    <ol className="min-w-0">
      {steps.map((s) => (
        <li key={s.key} className="flex gap-4 border-t border-border py-3 first:border-0 first:pt-0">
          <span aria-hidden className="grid h-6 w-6 shrink-0 place-items-center rounded-full border border-border bg-muted font-mono text-xs text-foreground">
            {s.n}
          </span>
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <span className="sr-only">Step {s.n}: </span>
              <span className="font-medium text-foreground [overflow-wrap:anywhere]">{s.label}</span>
              {s.basis && <BasisTag basis={s.basis} />}
            </div>
            {(s.formula || s.result) && (
              <div className="mt-1 font-mono text-13 text-muted-foreground [overflow-wrap:anywhere]">
                {s.formula}
                {s.formula && s.result && <span className="text-muted-foreground"> = </span>}
                {s.result && <span className="font-medium text-foreground">{s.result}</span>}
              </div>
            )}
          </div>
        </li>
      ))}
    </ol>
  );
}

export interface CalculationCardProps {
  containers: string[];
  explanation?: RecommendationExplanation;
  hideAveragePerPod: boolean;
}

const KIND_LABELS = { request: 'Request', limit: 'Limit' } as const;

function Derivation({ kind, resource, derivation, hideAveragePerPod }: { kind: 'request' | 'limit'; resource: Resource; derivation?: ValueDerivation; hideAveragePerPod: boolean }) {
  const steps = stepViews(derivation?.steps ?? [], { hideAveragePerPod });
  const value = parseResource(derivation?.value);
  return (
    <section aria-label={`${RESOURCE_LABELS[resource]} ${kind}`} className="min-w-0">
      <h3 className="mb-2 flex flex-wrap items-baseline gap-x-2 text-xs font-semibold text-muted-foreground">
        {RESOURCE_LABELS[resource]} {KIND_LABELS[kind].toLowerCase()}
        <span className="font-mono text-13 normal-case tracking-normal text-foreground">
          {value !== undefined ? formatResource(resource, value) : 'not recommended'}
        </span>
      </h3>
      {steps.length > 0 ? (
        <StepList steps={steps} />
      ) : (
        <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">{derivation?.reason ?? `The last analysis recorded no steps for the ${kind}.`}</p>
      )}
    </section>
  );
}

export function CalculationCard({ containers, explanation, hideAveragePerPod }: CalculationCardProps) {
  const [picked, setPicked] = useState<string | undefined>(undefined);
  const [resource, setResource] = useState<Resource>('cpu');
  const container = picked !== undefined && containers.includes(picked) ? picked : containers[0];
  const ready = !!explanation && explanation.containers.length > 0;
  const entry = ready && container !== undefined ? explanationFor(explanation, container) : undefined;
  const res = entry?.[resource];
  const checks = ready && container !== undefined ? otherChecks(explanation, container, resource) : [];
  const alsoWarned = ready ? containers.filter((c) => c !== container && (explanationFor(explanation, c)?.warnings.length ?? 0) > 0) : [];
  const bases = basesIn(stepViews([...(res?.request.steps ?? []), ...(res?.limit.steps ?? [])], { hideAveragePerPod }));

  return (
    <Section
      id="calculation"
      title="How it was calculated"
      description="Each number says which pods it comes from."
      actions={
        ready && (
          <>
            {containers.length > 1 && <CompactSelect label="Container" value={container ?? ''} options={containers} onChange={setPicked} />}
            <Segmented label="Resource" options={RESOURCE_OPTIONS} value={resource} onChange={setResource} />
          </>
        )
      }
    >
      {!res ? (
        <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">
          {explanation?.containers.length === 0 && explanation.reason ? (
            explanation.reason
          ) : (
            <>
              The last analysis has no calculation
              {container !== undefined && (
                <>
                  {' '}
                  for container <span className="font-mono">{container || '(unnamed)'}</span>
                </>
              )}
              .
            </>
          )}
        </p>
      ) : (
        <>
          <WarningList warnings={(entry?.warnings ?? []).map((w, i) => ({ key: `${i}`, title: '', detail: w }))} className="mb-4" />
          {alsoWarned.length > 0 && (
            <p className="mb-4 text-xs text-muted-foreground [overflow-wrap:anywhere]">
              There are also warnings for container <span className="font-mono text-foreground">{alsoWarned.map((c) => c || '(unnamed)').join(', ')}</span>.
            </p>
          )}
          {bases.length > 0 && (
            <div className="mb-3 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
              Key:
              {bases.map((b) => (
                <span key={b} className="inline-flex items-center gap-1.5">
                  <BasisTag basis={b} />
                  {BASIS_KEY_TEXT[b]}
                </span>
              ))}
            </div>
          )}
          <div className="space-y-5">
            <Derivation kind="request" resource={resource} derivation={res.request} hideAveragePerPod={hideAveragePerPod} />
            <Derivation kind="limit" resource={resource} derivation={res.limit} hideAveragePerPod={hideAveragePerPod} />
          </div>
          {res.reason && <p className="mt-4 border-t border-border pt-3 text-xs text-muted-foreground [overflow-wrap:anywhere]">{res.reason}</p>}
          {checks.length > 0 && (
            <section aria-label="Other checks" className="mt-4 border-t border-border pt-3">
              <h3 className="text-xs font-semibold text-muted-foreground">Other checks</h3>
              <ul className="mt-1 space-y-1 text-xs text-muted-foreground">
                {checks.map((c) => (
                  <li key={c} className="[overflow-wrap:anywhere]">
                    {c}
                  </li>
                ))}
              </ul>
            </section>
          )}
        </>
      )}
    </Section>
  );
}
