import type { ReactNode } from 'react';
import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { formatDistance } from 'date-fns';
import { ExternalLink, GitPullRequest, Pause } from 'lucide-react';
import { Link, Navigate, useLocation, useParams, useSearchParams } from 'react-router';
import { AREAS } from '@/areas';
import type { Area } from '@/areas/types';
import { ClusterNotes } from '@/components/ClusterNotes';
import { NodeBlockersCard } from '@/components/detail/NodeBlockersCard';
import { UsageSection } from '@/components/detail/UsageSection';
import { errorMessage } from '@/components/detail/usageQueries';
import { TailoringGPUs } from '@/components/gpu/TailoringGPUs';
import { Pill, type PillTone } from '@/components/ops';
import { Facts, Page, PageTabs, Panel, type Fact } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { webUrl } from '@/lib/changeHistory';
import { isComing } from '@/lib/effective';
import { changeRequestLabel } from '@/lib/fleet';
import { pluralCount, TONE_TEXT } from '@/lib/format';
import { gitOpsView, statusChangeLabel } from '@/lib/gitops';
import { withClusters, workloadPath, type WorkloadRef } from '@/lib/paths';
import { profileRecommendation } from '@/lib/profileRecommendation';
import { formatMemoryBytes } from '@/lib/resourceUnits';
import { useSelectedClusters, useServer } from '@/lib/server';
import { analysisLine, autoscalerChips, savingEstimate, summaryTiles } from '@/lib/tailoringDetail';
import { absentState, isAbsent } from '@/lib/workloadState';
import { useWorkloadBlockers } from '@/lib/useWorkloadBlockers';
import { fitProfile as toFitProfile } from '@/lib/v2/adapters';
import { isFinal, isMissing, isProblem, type Schemas } from '@/lib/v2/client';
import { changesQuery, effectiveSettingsQuery, fitProfileQuery, recommendationQuery, workloadQuery } from '@/lib/v2/queries';
import { AreaTab } from './AreaTab';
import { ScalingForecast, ScalingTab } from './ScalingTab';
import { SettingsTab } from './SettingsTab';
import { SizingTab } from './SizingTab';
import { TimelineTab } from './TimelineTab';
import { fitProfileRef, NO_FIT_PROFILE, workloadView, type WorkloadView } from './view';

const CHIP_TONE: Record<string, PillTone> = { HPA: 'hpa', KEDA: 'keda', VPA: 'vpa' };
const PR_TONE: Record<string, PillTone> = { merged: 'good', open: 'info', closed: 'bad' };

/** Where the sections of the page went that all were on it once, for links to them. */
const MOVED: Record<string, string> = {
  '#override': 'settings',
  '#pull-requests': 'settings',
  '#usage': 'usage',
  '#scaling-targets': 'scaling',
  '#summary': 'sizing',
  '#confidence': 'sizing',
  '#signals': 'sizing',
  '#gpus': 'sizing',
  '#profile-recommendation': 'sizing',
};

/** The tabs that only make sense for a workload Sartor analyzes. */
const ANALYSIS_TABS = [
  { path: 'sizing', label: 'Sizing' },
  { path: 'usage', label: 'Usage' },
  { path: 'scaling', label: 'Scaling' },
];

function toolNames(view: WorkloadView): string | undefined {
  const names = [...new Set(gitOpsView(view.tailoring.status.gitOps)?.owners.map((o) => o.tool) ?? [])];
  return names.length > 0 ? `Deployed by ${names.join(' and ')}.` : undefined;
}

function PullRequest({ status }: { status: WorkloadView['tailoring']['status'] }) {
  const url = webUrl(status.prUrl);
  const pill = (
    <Pill tone={PR_TONE[status.prState!] ?? 'neutral'}>
      <GitPullRequest aria-hidden />
      {statusChangeLabel(status)} {status.prState}
    </Pill>
  );
  if (!url) return pill;
  return (
    <a href={url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-primary hover:underline">
      {pill}
      <ExternalLink aria-hidden className="size-3.5" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

/** The numbers people open the page for, above its timeline. */
export function WorkloadFacts({ view }: { view: WorkloadView }) {
  const { workload, recommendation, tailoring, containers, ctx, analyzed } = view;
  const { status } = tailoring;
  const absent = isAbsent(workload);
  const { data: fitProfile } = useQuery({ ...fitProfileQuery(fitProfileRef(workload)), select: toFitProfile, retry: false });
  const blockers = useWorkloadBlockers(view.target).data?.items.filter((b) => b.effect !== 'none') ?? [];
  const chips = autoscalerChips(ctx);
  const saving = absent ? undefined : savingEstimate(containers, ctx);
  const limits = containers.map((c) => c.current.memoryLimit).filter((v) => v !== undefined);
  const applied = profileRecommendation(tailoring, fitProfile);
  const strategy = workload.tailoring
    ? applied?.applied
      ? `sized with the recommended ${applied.recommended?.strategy} strategy`
      : (fitProfile?.spec?.strategy ?? recommendation.strategy)?.trim()
    : (workload.strategy ?? recommendation.strategy);

  const [cpu, memory, , pods] = summaryTiles(containers, ctx);
  const requested = ({ label, current, recommended }: typeof cpu): Fact => ({
    label: label.replace(' · per pod', ' per pod'),
    value: current,
    note: !absent && recommended && recommended !== current ? `recommended ${recommended}` : undefined,
  });
  const facts: Fact[] = [
    ...(analyzed
      ? [
          requested(cpu),
          requested(memory),
          { label: 'Memory limit per pod', value: limits.length > 0 ? formatMemoryBytes(limits.reduce((a, b) => a + b, 0)) : 'none', note: limits.length > 0 && limits.length < containers.length ? `set on ${limits.length} of ${containers.length} containers` : undefined },
          { label: pods.label.replace(' · per day', ' per day'), value: pods.current },
        ]
      : []),
    {
      label: 'Autoscaler',
      value:
        chips.length > 0 ? (
          <span className="flex flex-wrap gap-1">
            {chips.map((chip, i) => (
              <Pill key={`${chip.text}-${i}`} tone={CHIP_TONE[chip.kind] ?? 'neutral'} className="max-w-full truncate">
                {chip.text}
              </Pill>
            ))}
          </span>
        ) : ctx.scalingReported || status.autoscalers ? (
          'None'
        ) : (
          'Not reported'
        ),
    },
    ...(saving
      ? [
          {
            label: saving.lines.some((l) => l.tone === 'good') ? 'Estimated saving' : 'Estimated change',
            value: saving.lines.map((l, i) => (
              <span key={l.resource} className={TONE_TEXT[l.tone]}>
                {i > 0 && ', '}
                {l.text}
              </span>
            )),
          },
        ]
      : []),
    ...(status.prState ? [{ label: 'Pull request', value: <PullRequest status={status} />, note: status.prWarning && <a href="#attention" className="text-warn hover:underline">check before merging</a> }] : []),
    ...(blockers.length > 0
      ? [
          {
            label: 'Nodes',
            value: (
              <a href="#node-blockers" className="text-warn hover:underline">
                {pluralCount(blockers.length, 'blocker')}
              </a>
            ),
          },
        ]
      : []),
    { label: workload.fitProfile ? 'Fit profile' : 'Sized by', value: workload.fitProfile || (workload.tailoring ? 'its Tailoring' : 'its policies'), note: workload.fitProfileFound === false ? NO_FIT_PROFILE : strategy },
  ];
  return (
    <Panel>
      <Facts facts={facts} />
    </Panel>
  );
}

/** Which of the workloads that fit the address is meant, or why there is none. */
function WorkloadProblem({ error, workload, onRetry }: { error: unknown; workload: WorkloadRef; onRetry: () => void }) {
  const [selected] = useSelectedClusters();
  const back = (
    <Button asChild variant="outline">
      <Link to={withClusters('/workloads', selected)}>All workloads</Link>
    </Button>
  );
  if (isProblem(error, 'ambiguous_workload') && error.choices.length > 0) {
    const pathOf = (choice: string) => workloadPath(choice.startsWith(`${workload.kind}.`) ? { ...workload, kind: choice } : { ...workload, component: choice });
    return (
      <Panel flush>
        <State kind="noMatch" title="Which one do you mean?">
          <ul className="mt-1 grid gap-1">
            {error.choices.map((choice) => (
              <li key={choice}>
                <Link to={withClusters(pathOf(choice), selected)} className="font-mono text-13 text-primary hover:underline">
                  {choice}
                </Link>
              </li>
            ))}
          </ul>
        </State>
      </Panel>
    );
  }
  const missing = isMissing(error);
  return (
    <Panel flush>
      <State
        kind={missing ? 'noMatch' : 'away'}
        title={missing ? 'There is no such workload' : "The workload can't be loaded"}
        action={
          <>
            {!isFinal(error) && <Button onClick={onRetry}>Try again</Button>}
            {back}
          </>
        }
      >
        {missing ? "It may have been removed, or the API key doesn't allow it." : errorMessage(error)}
      </State>
    </Panel>
  );
}

/** What there is instead of recommendations, and the pull requests that nobody follows any more. */
function NotFollowed({ workload, settings }: { workload: WorkloadRef; settings: Schemas['EffectiveSettings'] }) {
  const { data } = useInfiniteQuery(changesQuery(workload));
  const [selected] = useSelectedClusters();
  const coming = isComing(settings);
  const changes = data?.pages.flatMap((page) => page.items) ?? [];
  // After a Tailoring was replaced, two changes can have the same pull request.
  const open = settings.tailoring ? [] : [...new Map(changes.filter((c) => c.phase === 'opened').map((c) => [c.url ?? c.id, c])).values()];
  if (!coming && open.length === 0) return null;
  return (
    <Panel flush>
      {coming && (
        <State kind="empty" title="Recommendations are still coming">
          A policy selects this workload, but Sartor hasn&apos;t started to analyze it. New workloads are added step by step, so it can take a while when there are many. This page updates by itself.
        </State>
      )}
      {open.map((c) => (
        <State key={c.id} kind="partial" title={`${changeRequestLabel({ provider: c.provider ?? '', number: c.number ?? 0 })} was open when Sartor last looked`}>
          {coming ? 'Sartor goes on with it once it analyzes the workload.' : "Sartor doesn't follow it any more, so merge or close it yourself."}{' '}
          <Link to={withClusters(`/changes/${encodeURIComponent(c.id)}`, selected)} className="text-primary hover:underline">
            Show the change
          </Link>
        </State>
      ))}
    </Panel>
  );
}

/** The numbers of a deleted workload stay, but nobody should take them for today's. */
function Absent({ workload, now }: { workload: Schemas['WorkloadDetail']; now: number }) {
  const { lastAnalysis, cluster } = workload;
  const { id, why } = absentState(workload);
  return (
    <Panel flush>
      <State kind="partial" title={id === 'gone' ? `This workload is no longer in ${cluster || 'the cluster'}` : id === 'noPods' ? 'This workload has no pods' : "This workload can't be analyzed"}>
        {id === 'gone' ? '' : `${why} `}
        {lastAnalysis
          ? `Sartor last analyzed it ${formatDistance(new Date(lastAnalysis), now, { addSuffix: true })}. The recommendation is from then and not counted in the savings.`
          : 'Sartor never analyzed it.'}{' '}
        When the workload {id === 'noPods' ? 'has pods again' : 'is back'}, Sartor goes on by itself.
      </State>
    </Panel>
  );
}

function NoAnalysis({ view }: { view: WorkloadView }) {
  return (
    <Panel flush>
      <State kind="empty" title={view.workload.tailoring ? 'Not analyzed yet' : 'Recommendations are still coming'}>
        {view.workload.tailoring
          ? 'Recommendations are here once Sartor has analyzed this workload.'
          : 'A policy selects this workload, and its first analysis is due. It can take a while when there are many. This page updates by itself.'}
      </State>
    </Panel>
  );
}

export default function Workload({ areas = AREAS }: { areas?: Area[] }) {
  const params = useParams<{ cluster: string; namespace: string; kind: string; name: string; tab: string }>();
  const [searchParams] = useSearchParams();
  const { hash } = useLocation();
  const [selected] = useSelectedClusters();
  const server = useServer();
  const { info, showClusters } = server;
  const { tab } = params;
  const asked: WorkloadRef = {
    cluster: params.cluster ?? '',
    namespace: params.namespace ?? '',
    kind: params.kind ?? '',
    name: params.name ?? '',
    component: searchParams.get('component') || undefined,
  };
  const pathOf = (path?: string) => withClusters(workloadPath(asked, path), selected);

  const workloadQ = useQuery({ ...workloadQuery(asked), refetchInterval: 60_000 });
  const recommendationQ = useQuery({ ...recommendationQuery(asked), refetchInterval: 60_000 });
  const workload = workloadQ.data;
  const error = workload ? !recommendationQ.data && recommendationQ.error : workloadQ.error;
  const unknown = isProblem(error, 'not_found');
  // A workload without a Tailoring has no recommendation, but policies and an override can apply to it.
  const settingsQ = useQuery({ ...effectiveSettingsQuery(asked), enabled: unknown });
  const view = workload && recommendationQ.data ? workloadView(workload, recommendationQ.data, info?.cluster) : undefined;
  const plain = !view && unknown ? settingsQ.data : undefined;

  if (!tab && Object.hasOwn(MOVED, hash)) return <Navigate to={`${pathOf(MOVED[hash])}${hash}`} replace />;

  const areaTabs = areas.flatMap((area) => area.workloadTabs ?? []);
  const shownTabs = areaTabs.filter((t) => t.shown?.(server) ?? true);
  const tabs = [
    { to: pathOf(), label: 'Timeline', end: true },
    ...[...(plain ? [] : ANALYSIS_TABS), ...shownTabs, { path: 'settings', label: 'Settings' }].map(({ path, label }) => ({ to: pathOf(path), label })),
  ];
  const identity = view?.target ?? plain?.workload ?? asked;
  const analysed = view && analysisLine(view.tailoring.status.lastAnalysis?.timestamp, view.tailoring.status.lastAnalysis?.analysisWindow);
  const own = view?.workload.tailoring;
  const sentence = [
    `${identity.kind || 'Workload'} in namespace ${identity.namespace}${showClusters ? `, cluster ${identity.cluster}` : ''}.`,
    own && (own.name !== identity.name || own.namespace !== identity.namespace) && `Its Tailoring is ${own.namespace}/${own.name}.`,
    plain && !plain.tailoring && 'It has no Tailoring.',
    view && toolNames(view),
    analysed && `${analysed.charAt(0).toUpperCase()}${analysed.slice(1).replace(' · ', ', ')}.`,
  ].filter(Boolean).join(' ');

  const absent = !!view && isAbsent(view.workload);
  const frame = (children: ReactNode, withTabs = true) => (
    <Page
      title={`${identity.name}${identity.component ? `/${identity.component}` : ''}`}
      sentence={sentence}
      crumbs={[{ label: 'Workloads', to: withClusters('/workloads', selected) }, ...(showClusters ? [{ label: asked.cluster, to: withClusters('/workloads', [asked.cluster]) }] : [])]}
      actions={
        view?.tailoring.spec.paused && (
          <Pill tone="warn">
            <Pause aria-hidden /> Paused
          </Pill>
        )
      }
      tabs={
        <>
          <ClusterNotes clusters={[asked.cluster]} />
          {withTabs && <PageTabs label="Workload" tabs={tabs} />}
        </>
      }
    >
      {absent && tab !== 'settings' && <Absent workload={view.workload} now={workloadQ.dataUpdatedAt} />}
      {children}
    </Page>
  );

  if (!view && !plain) {
    if (!error || (unknown && settingsQ.isPending)) {
      return frame(
        <Panel flush>
          <Loading what="the workload" />
        </Panel>,
      );
    }
    const retry = () => Promise.all([workloadQ.refetch(), recommendationQ.refetch()]);
    return frame(<WorkloadProblem error={error} workload={asked} onRetry={retry} />, false);
  }

  if (!tab) {
    return frame(
      <>
        {view ? <WorkloadFacts view={view} /> : plain && <NotFollowed workload={asked} settings={plain} />}
        {view && !view.analyzed && !absent && <NoAnalysis view={view} />}
        <TimelineTab workload={identity} address={asked} view={view} sources={areas.flatMap((area) => area.timeline ?? [])} />
        <NodeBlockersCard workload={identity} />
      </>,
    );
  }
  if (tab === 'settings') return frame(<SettingsTab workload={view?.target ?? asked} view={view} />);

  const added = shownTabs.find((t) => t.path === tab);
  if (added) return frame(<AreaTab key={added.path} tab={added} workload={view?.target ?? asked} />);

  if (ANALYSIS_TABS.some((t) => t.path === tab)) {
    if (!view) {
      return frame(
        <Panel flush>
          <State kind="empty" title="Sartor doesn't analyze this workload">
            So there is no usage and no recommendation here. A policy or a Tailoring adds it.
          </State>
        </Panel>,
      );
    }
    if (!view.analyzed) {
      return frame(
        <>
          {!absent && <NoAnalysis view={view} />}
          {tab === 'sizing' && <TailoringGPUs tailoring={view.tailoring} />}
          {tab === 'scaling' && <ScalingForecast view={view} />}
        </>,
      );
    }
    if (tab === 'sizing') return frame(<SizingTab view={view} />);
    if (tab === 'usage') return frame(<UsageSection target={view.target} containers={view.containers} ctx={view.ctx} />);
    return frame(<ScalingTab view={view} />);
  }

  const hidden = areaTabs.find((t) => t.path === tab);
  return frame(
    <Panel flush>
      <State kind={hidden ? 'outdated' : 'noMatch'} title={hidden ? `${hidden.label} isn't available here` : 'This page has no such tab'} action={<Button asChild variant="outline"><Link to={pathOf()}>Timeline</Link></Button>}>
        {hidden ? "The server is too old for it, or the API key doesn't allow it." : 'The address may be mistyped.'}
      </State>
    </Panel>,
  );
}
