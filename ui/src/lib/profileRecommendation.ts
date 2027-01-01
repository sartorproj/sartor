import { asList, asRecord, type FitProfile, type Tailoring } from './api';
import { recommendationConfidence } from './confidence';
import { isFiniteNumber } from './format';

export const DEFAULT_MIN_CONFIDENCE = 80;

const PATTERN_LABELS: Record<string, string> = {
  steady: 'Steady',
  bursty: 'Bursty',
  seasonal: 'Seasonal',
  hpaDriven: 'HPA-driven',
  constrained: 'Short of resources',
  irregular: 'Irregular',
  unknown: 'Not clear yet',
};

/** The usage pattern in words; patterns added by newer servers are shown as sent. */
export function patternLabel(pattern: string): string {
  return Object.hasOwn(PATTERN_LABELS, pattern) ? PATTERN_LABELS[pattern] : pattern;
}

export interface EvidenceView {
  label: string;
  value: string;
  /** The metrics backend does not have this signal. */
  unknown: boolean;
}

export interface ProfileSettings {
  /** "apps/daily-cycle", or only the name when it is in the Tailoring's namespace. */
  profile?: string;
  strategy?: string;
  /** "requests buffer 20%"; empty when the strategy's defaults apply. */
  parameters: string[];
}

export interface ProfileRecommendationView {
  pattern: string;
  /** 0-100; undefined when the pattern is unknown. */
  confidence?: number;
  headline: string;
  reason?: string;
  evidence: EvidenceView[];
  /** The settings of the referenced FitProfile. */
  active: ProfileSettings;
  /** undefined when the active settings already suit the workload, or nothing can be recommended. */
  recommended?: ProfileSettings;
  applied: boolean;
  /** What happens with the recommendation, or what to do to use it. */
  next?: string;
  /** Why applied settings can still lead to no pull or merge request, or to one that only raises values. */
  held?: string;
}

function text(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined;
}

const words = (key: string) => key.replace(/([a-z0-9])([A-Z])/g, '$1 $2').toLowerCase();

function parameterText(key: string, value: unknown): string {
  if (key.endsWith('Percent') && isFiniteNumber(value)) return `${words(key.slice(0, -'Percent'.length))} ${value}%`;
  return `${words(key)} ${typeof value === 'object' && value !== null ? JSON.stringify(value) : String(value)}`;
}

function parameterTexts(raw: unknown): string[] {
  return Object.entries(asRecord(raw))
    .filter(([, value]) => value !== undefined && value !== null)
    .map(([key, value]) => parameterText(key, value));
}

function profileName(ref: unknown, namespace: string): string | undefined {
  const r = asRecord(ref);
  const name = text(r.name);
  const refNamespace = text(r.namespace);
  return name && refNamespace && refNamespace !== namespace ? `${refNamespace}/${name}` : name;
}

function nextStep(view: Pick<ProfileRecommendationView, 'recommended' | 'applied' | 'confidence' | 'active'>, tailoring: Tailoring): string | undefined {
  const { recommended, applied, confidence = 0, active } = view;
  const fallback = active.profile ?? 'the referenced FitProfile';
  if (!tailoring.spec.fitProfileRef.name) return applied ? 'Applied because of the setting "Strategy that suits the usage" of a policy or the override.' : recommended && 'To use it, change the settings of a policy or of the override.';
  if (applied) return `Applied because the Tailoring sets fitProfileMode: auto. ${fallback} stays the fallback.`;
  if (!recommended) return undefined;
  const spec = asRecord(tailoring.spec);
  if (spec.fitProfileMode === 'auto') {
    const min = isFiniteNumber(spec.fitProfileMinConfidence) ? spec.fitProfileMinConfidence : DEFAULT_MIN_CONFIDENCE;
    if (confidence < min) return `Not applied: fitProfileMode: auto needs a pattern confidence of at least ${min}%. ${fallback} stays in use.`;
    const resolved = tailoring.status.conditions?.find((c) => c.type === 'FitProfileResolved');
    if (resolved?.status === 'False') return 'Not applied: the referenced FitProfile is missing or invalid, so its limits are not known.';
    return `Not applied yet: fitProfileMode: auto waits until two analyses in a row agree. ${fallback} stays in use.`;
  }
  return recommended.profile
    ? `Advice only. To use it, point fitProfileRef at ${recommended.profile}, or set fitProfileMode: auto.`
    : 'Advice only. Sartor found no FitProfile with these settings: create one, or set fitProfileMode: auto.';
}

function headline(pattern: string, recommended: ProfileSettings | undefined, applied: boolean, active: ProfileSettings): string {
  if (pattern === 'unknown') return 'No profile recommended yet';
  if (!recommended) return active.profile ? `${active.profile} suits this workload` : 'The settings in use suit this workload';
  if (applied) return `Sized with the recommended ${recommended.strategy ?? ''} settings`.replace('  ', ' ');
  if (recommended.profile) return `Switch to ${recommended.profile}`;
  return recommended.strategy === active.strategy ? `Keep ${recommended.strategy}, with other settings` : `Switch to the ${recommended.strategy} strategy`;
}

/** status.profileRecommendation for display; undefined when the server does not report one. */
export function profileRecommendation(tailoring: Tailoring, fitProfile?: FitProfile): ProfileRecommendationView | undefined {
  const r = asRecord(asRecord(tailoring.status).profileRecommendation);
  const pattern = text(r.pattern);
  if (!pattern) return undefined;
  const { namespace } = tailoring.metadata;
  const active: ProfileSettings = {
    profile: profileName(tailoring.spec.fitProfileRef, namespace),
    strategy: text(fitProfile?.spec?.strategy),
    parameters: parameterTexts(fitProfile?.spec?.parameters),
  };
  const applied = r.applied === true;
  const strategy = text(r.strategy);
  const differs = pattern !== 'unknown' && strategy !== undefined && (applied || r.matchesActive !== true);
  // Applied settings come from the pattern, not from the FitProfile that happens to match them.
  const recommended = differs ? { profile: applied ? undefined : profileName(r.fitProfileRef, namespace), strategy, parameters: parameterTexts(r.parameters) } : undefined;
  const trust = recommendationConfidence(tailoring);
  const confidence = pattern !== 'unknown' && isFiniteNumber(r.confidence) ? Math.min(100, Math.max(0, Math.round(r.confidence))) : undefined;
  return {
    pattern,
    confidence,
    headline: headline(pattern, recommended, applied, active),
    reason: text(r.reason),
    evidence: asList(r.evidence).flatMap((item) => {
      const e = asRecord(item);
      const value = isFiniteNumber(e.value) ? String(e.value) : text(e.value);
      const label = text(e.label) ?? text(e.key);
      return label && value ? [{ label, value, unknown: value === 'unknown' }] : [];
    }),
    active,
    recommended,
    applied,
    held:
      applied && trust?.held
        ? `The recommendation confidence is low (${trust.score} of 100), so nothing is lowered for now: Sartor opens no pull or merge request, or one that only raises values.`
        : undefined,
    next: nextStep({ recommended, applied, confidence, active }, tailoring),
  };
}
