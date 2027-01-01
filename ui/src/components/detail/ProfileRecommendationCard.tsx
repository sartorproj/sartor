import { patternLabel, type ProfileRecommendationView, type ProfileSettings } from '@/lib/profileRecommendation';
import { cn } from '@/lib/utils';
import { Eyebrow, Pill } from '../ops';
import { ScoreMeter, Section } from './primitives';

function Settings({ title, settings, highlight }: { title: string; settings: ProfileSettings; highlight?: boolean }) {
  return (
    <div className={cn('min-w-0 rounded-md border px-3 py-2', highlight ? 'border-info/30 bg-info/[0.06]' : 'border-border')}>
      <div className="text-xs text-muted-foreground">{title}</div>
      <div className="mt-0.5 flex min-w-0 flex-wrap items-baseline gap-x-2 text-13">
        <span className={cn('font-mono font-semibold [overflow-wrap:anywhere]', highlight ? 'text-info' : 'text-foreground')}>
          {settings.profile ?? settings.strategy ?? 'not reported'}
        </span>
        {settings.profile && settings.strategy && <span className="text-muted-foreground">{settings.strategy}</span>}
      </div>
      {settings.strategy && (
        <div className="mt-0.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">
          {settings.parameters.join(' · ') || 'strategy defaults'}
        </div>
      )}
    </div>
  );
}

/** Which strategy settings suit the workload's usage pattern, how certain that is, and the evidence. */
export function ProfileRecommendationCard({ view }: { view: ProfileRecommendationView }) {
  const { recommended, applied } = view;
  return (
    <Section
      id="profile-recommendation"
      title="Fit profile"
      description="The strategy that suits how this workload uses CPU and memory."
      actions={
        <>
          <span className="text-xs text-muted-foreground">Usage pattern</span>
          <Pill tone={view.pattern === 'constrained' ? 'warn' : view.pattern === 'unknown' ? 'neutral' : 'info'}>{patternLabel(view.pattern)}</Pill>
        </>
      }
    >
      <div className="flex flex-col gap-4 md:flex-row md:items-start">
        <div className="min-w-0 flex-1">
          <h3 className="text-base font-semibold text-foreground [overflow-wrap:anywhere]">{view.headline}</h3>
          {view.reason && <p className="mt-1 max-w-[900px] text-13 text-muted-foreground [overflow-wrap:anywhere]">{view.reason}</p>}
          <div className={cn('mt-3 grid max-w-[760px] gap-3', recommended && 'sm:grid-cols-2')}>
            <Settings title={applied ? 'Referenced, now the fallback' : 'In use'} settings={view.active} />
            {recommended && <Settings title={applied ? 'In use' : 'Recommended'} settings={recommended} highlight />}
          </div>
          {view.held && (
            <p className="mt-2.5 max-w-[900px] text-13 text-warn [overflow-wrap:anywhere]">
              {view.held}{' '}
              <a href="#confidence" className="underline underline-offset-2">
                See why
              </a>
            </p>
          )}
          {view.next && <p className="mt-2.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">{view.next}</p>}
        </div>
        {view.confidence !== undefined && (
          <ScoreMeter label="Pattern confidence" value={view.confidence} unit="%" note="that the usage pattern is right" />
        )}
      </div>
      {view.evidence.length > 0 && (
        <div className="mt-4 border-t border-border pt-3">
          <h3>
            <Eyebrow>Evidence</Eyebrow>
          </h3>
          <dl className="mt-1.5 grid gap-x-8 lg:grid-cols-2">
            {view.evidence.map((e, i) => (
              <div key={i} className="flex items-baseline justify-between gap-4 border-b border-border/60 py-1.5 text-13">
                <dt className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">{e.label}</dt>
                <dd className={cn('shrink-0 font-mono tabular-nums', e.unknown ? 'text-warn' : 'text-foreground')}>{e.unknown ? 'no metrics' : e.value}</dd>
              </div>
            ))}
          </dl>
        </div>
      )}
    </Section>
  );
}
