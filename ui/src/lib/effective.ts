import { THROTTLED_SHORT_PERCENT, type ContainerSignals } from './provisioning';
import { formatResource, memoryUnitFor } from './resourceUnits';
import { settingValue } from './sizing';
import { FIELDS, type ContainerResources, type ResourceField } from './tailoringDetail';
import type { Schemas } from './v2/client';

type Source = Schemas['SettingSource'];
type Block = Schemas['EffectiveSettings']['writes']['blockedBy'][number];

const SOURCES: Record<string, string> = {
  tailoring: 'Tailoring',
  fitProfile: 'Fit Profile',
  override: 'Override',
  policy: 'Policy',
  atelier: 'Atelier',
  namespace: 'Namespace',
  default: 'Built-in default',
  workload: 'Annotation of the workload',
};

export function sourceText({ type, name, preset }: Source): string {
  const label = Object.hasOwn(SOURCES, type) ? SOURCES[type] : type;
  const named = name && type !== 'override' && type !== 'default' ? `${label} ${name}` : label;
  return preset ? `${named} (preset ${preset})` : named;
}

/** Why there is no change, and what helps, in plain words. */
export function blockText({ code, source }: Block, hasTailoring: boolean): { why: string; help?: string } {
  const policy = source?.type === 'policy' && source.name ? `The policy ${source.name}` : 'A policy';
  switch (code) {
    case 'optedOut':
      return { why: 'An annotation turns Sartor off for this workload or its namespace.', help: 'Remove the annotation, such as sartor.sartorproj.io/write-back, to turn it on again.' };
    case 'paused':
      return source?.type === 'override'
        ? { why: 'The override of this workload pauses it.', help: 'Change the override below to go on.' }
        : { why: 'The Tailoring of this workload is paused.', help: 'Set spec.paused of the Tailoring to false to go on.' };
    case 'recommendOnly':
      return { why: `${policy} only allows recommendations.`, help: 'A policy with a higher priority can allow changes.' };
    case 'guardrailConflict':
      return { why: 'The guardrails contradict each other: no value fits all of them.', help: 'Change one of the policies below.' };
    case 'noFile':
      return {
        why: "Sartor doesn't know which file in Git has the resources of this workload.",
        help: hasTailoring ? 'Set spec.writeBack of the Tailoring.' : 'Name the file in the override of this workload.',
      };
    case 'writesDisabled':
      return { why: "This server doesn't make changes, for any workload.", help: 'It was started without --enable-git-writeback, which changes without Git need too.' };
    case 'signInRequired':
      return { why: `${policy} requires an approval, but nobody can sign in to this server to give one.`, help: 'Set up sign-in for the server, or change the policy.' };
    case 'ignored':
      return { why: 'The last pull request was closed with the label sartor-ignore.', help: 'Remove the label from it to get pull requests again.' };
    case 'controllerRunning':
      return {
        why: 'A controller in the cluster still analyzes this workload. It knows neither policies nor overrides, so they have no effect yet.',
        help: 'They count once the agent has replaced the controller.',
      };
    case 'clusterUnavailable':
      return { why: "The server can't reach the cluster of this workload at the moment.", help: 'It goes on by itself when the agent is back.' };
    case 'noTailoring':
      return {
        why: 'Sartor doesn\'t analyze this workload: it has no Tailoring, and no policy applies to it.',
        help: 'Create a policy or a Tailoring for it.',
      };
    case 'noApprover':
      return { why: 'Somebody has to approve what the agent applies, and nobody can do that for this workload.', help: 'An admin can give somebody the role approver, who then signs in once.' };
    case 'agentCannotApply':
      return { why: "The agent of this cluster isn't allowed to change pods in this namespace, or misses something for it.", help: 'It is turned on where the agent is installed. A policy can also choose pull requests.' };
    case 'kindNotSupported':
      return { why: "The agent can't change workloads of this kind.", help: 'A policy or the override can choose pull requests.' };
    case 'kubernetesTooOld':
      return { why: "The agent can't change running pods in this cluster.", help: 'The cluster needs that ability, which usually comes with Kubernetes 1.33, and older versions of the agent need Kubernetes 1.36. Update whichever is older, or choose pull requests in a policy.' };
    case 'changesPaused':
      return { why: 'The changes without Git are paused here.', help: 'An admin lets them go on under Changes, Without Git.' };
    case 'changesStopped':
      return { why: 'The changes without Git are stopped here.', help: 'An admin lets them go on under Changes, Without Git.' };
    default:
      return { why: '' };
  }
}

/** The reasons in the order to read them. When the workload isn't analyzed, solving another one changes nothing. */
export function blocksOf(blocks: Block[], hasTailoring: boolean): (Block & { why: string; help?: string })[] {
  const analyzed = isAnalyzed(blocks);
  const all = blocks.map((block) => {
    const { why, help } = blockText(block, hasTailoring);
    return { ...block, why, help: analyzed || block.code === 'noTailoring' ? help : undefined };
  });
  return [...all.filter((b) => b.code === 'noTailoring'), ...all.filter((b) => b.code !== 'noTailoring')];
}

/** Whether a policy selects a workload that the server hasn't added to those it analyzes yet, if it isn't known there. */
export const isComing = ({ tailoring, policies, writes }: Schemas['EffectiveSettings']) =>
  !tailoring && policies.length > 0 && !writes.blockedBy.some(({ code }) => ['noTailoring', 'controllerRunning', 'clusterUnavailable'].includes(code));

export const isAnalyzed = (blocks: Block[]) => !blocks.some((b) => b.code === 'noTailoring');

/** How far one change moves a value; undefined without a limit, or when the server doesn't say. */
function changeLimit(guardrails: Schemas['EffectiveSetting'][]) {
  const found = guardrails.find((s) => s.name === 'maxChangePercent');
  // 0 only counts for the analysis: what is written then has no limit.
  if (!found || typeof found.value !== 'number' || found.value <= 0 || found.value >= 100) return undefined;
  return { percent: found.value, chosen: found.source.type !== 'default' && found.source.type !== 'atelier' };
}

/** The recommended values that are further away than one change goes, such as "CPU request of app (200m to 66m)". */
export function beyondOneChange(guardrails: Schemas['EffectiveSetting'][], containers: ContainerResources[], signals: ContainerSignals[] = []): string[] {
  const limit = changeLimit(guardrails);
  if (!limit) return [];
  return containers.flatMap(({ name, current, recommended }) => {
    const signal = signals.find((s) => s.name === name);
    const short = { cpu: (signal?.throttledPercent ?? 0) >= THROTTLED_SHORT_PERCENT, memory: (signal?.oomKills ?? 0) > 0 };
    return (Object.keys(FIELDS) as ResourceField[]).flatMap((field) => {
      const [from, to] = [current[field], recommended[field]];
      const { resource, label } = FIELDS[field];
      if (!from || to === undefined || (to > from && !limit.chosen && short[resource])) return [];
      const rounding = resource === 'cpu' ? 0.001 : 1;
      if (Math.abs(to - from) <= (from * limit.percent) / 100 + rounding) return [];
      const unit = resource === 'memory' ? memoryUnitFor(from, to) : undefined;
      return [`${label} of ${name} (${formatResource(resource, from, unit)} to ${formatResource(resource, to, unit)})`];
    });
  });
}

/** When the next change comes, if nothing stops it. */
export function nextText({ settings, guardrails }: Pick<Schemas['EffectiveSettings'], 'settings' | 'guardrails'>): string {
  const value = (name: string) => {
    const found = settings.find((s) => s.name === name);
    return found && settingValue(name, found.value);
  };
  const [change, cooldown] = [value('minChangePercent'), value('cooldownPeriod')];
  const limit = changeLimit(guardrails);
  return [
    change ? `There is one when a recommendation differs by at least ${change} from the values now` : 'There is one when a recommendation differs enough from the values now',
    cooldown ? `, and not sooner than ${cooldown} after the last one.` : '.',
    limit ? ` Each moves a value by at most ${limit.percent}%, so a bigger change takes several.` : '',
    limit && !limit.chosen ? ' Raises after an OOM kill or with heavy throttling go all the way at once.' : '',
  ].join('');
}
