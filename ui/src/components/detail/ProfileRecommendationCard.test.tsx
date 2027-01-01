import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import type { FitProfile, Tailoring } from '@/lib/api';
import { profileRecommendation } from '@/lib/profileRecommendation';
import { PROFILE_RECOMMENDATION } from '@/lib/serverContract.fixtures';
import { ProfileRecommendationCard } from './ProfileRecommendationCard';

const FIT_PROFILE = {
  metadata: { name: 'balanced', namespace: 'apps' },
  spec: { strategy: 'percentile', parameters: { requestsBufferPercent: 20, limitsBufferPercent: 30 } },
} as unknown as FitProfile;

const tailoring = (recommendation: unknown, spec: Record<string, unknown> = {}, conditions: unknown[] = []) =>
  ({
    metadata: { name: 'example-api', namespace: 'apps' },
    spec: { target: { kind: 'Deployment', name: 'example-api' }, fitProfileRef: { name: 'balanced' }, ...spec },
    status: { conditions, profileRecommendation: recommendation },
  }) as unknown as Tailoring;

const view = (overrides: Record<string, unknown> = {}, spec?: Record<string, unknown>, conditions?: unknown[]) =>
  profileRecommendation(tailoring({ ...PROFILE_RECOMMENDATION, ...overrides }, spec, conditions), FIT_PROFILE)!;

const text = (overrides?: Record<string, unknown>, spec?: Record<string, unknown>) =>
  renderToStaticMarkup(<ProfileRecommendationCard view={view(overrides, spec)} />).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ');

describe('profileRecommendation', () => {
  test('a server without the field has no recommendation', () => {
    for (const raw of [undefined, null, 'seasonal', [], {}, { pattern: '' }]) {
      expect(profileRecommendation(tailoring(raw), FIT_PROFILE)).toBeUndefined();
    }
  });

  test('settings without a matching FitProfile', () => {
    const v = view();
    expect(v.headline).toBe('Switch to the dsp strategy');
    expect(v.active).toEqual({ profile: 'balanced', strategy: 'percentile', parameters: ['requests buffer 20%', 'limits buffer 30%'] });
    expect(v.recommended).toEqual({ profile: undefined, strategy: 'dsp', parameters: ['max change 50%'] });
    expect(v.next).toContain('Sartor found no FitProfile with these settings');
  });

  test('names an existing FitProfile, with the namespace only when it is another one', () => {
    expect(view({ fitProfileRef: { name: 'daily-cycle' } }).headline).toBe('Switch to daily-cycle');
    expect(view({ fitProfileRef: { name: 'daily-cycle', namespace: 'apps' } }).recommended?.profile).toBe('daily-cycle');
    expect(view({ fitProfileRef: { name: 'daily-cycle', namespace: 'shared' } }).next).toContain('point fitProfileRef at shared/daily-cycle');
  });

  test('the same strategy with other settings is not called a switch of strategy', () => {
    expect(view({ strategy: 'percentile', parameters: { requestsBufferPercent: 40 } }).headline).toBe('Keep percentile, with other settings');
  });

  test('settings that already match have nothing to change', () => {
    const v = view({ matchesActive: true });
    expect(v.headline).toBe('balanced suits this workload');
    expect(v.recommended).toBeUndefined();
    expect(v.next).toBeUndefined();
  });

  test('an unknown pattern recommends nothing and claims no confidence', () => {
    const v = view({ pattern: 'unknown', confidence: 0, strategy: 'percentile', matchesActive: true });
    expect(v.headline).toBe('No profile recommended yet');
    expect(v.confidence).toBeUndefined();
    expect(v.recommended).toBeUndefined();
  });

  test('auto mode says whether the settings are applied, and why not', () => {
    const auto = { fitProfileMode: 'auto' };
    const applied = view({ applied: true, matchesActive: true, fitProfileRef: { name: 'daily-cycle' } }, auto);
    expect(applied.headline).toBe('Sized with the recommended dsp settings');
    expect(applied.recommended?.strategy).toBe('dsp');
    expect(applied.recommended?.profile).toBeUndefined();
    expect(applied.next).toContain('balanced stays the fallback');
    expect(view({}, auto).next).toContain('two analyses in a row');
    expect(view({ confidence: 70 }, auto).next).toContain('at least 80%');
    expect(view({ confidence: 92 }, { ...auto, fitProfileMinConfidence: 95 }).next).toContain('at least 95%');
    expect(view({}, auto, [{ type: 'FitProfileResolved', status: 'False', reason: 'FitProfileFallback' }]).next).toContain('missing or invalid');
  });

  test('says why applied settings lower nothing while the recommendation confidence is low', () => {
    const held = (applied: boolean, score: number, level: string) => {
      const t = tailoring({ ...PROFILE_RECOMMENDATION, applied }, { fitProfileMode: 'auto' });
      t.status.lastAnalysis = { confidence: { score, level } } as unknown as Tailoring['status']['lastAnalysis'];
      return profileRecommendation(t, FIT_PROFILE)?.held;
    };
    expect(held(true, 32, 'low')).toContain('recommendation confidence is low (32 of 100)');
    expect(held(true, 62, 'medium')).toBeUndefined();
    expect(held(false, 32, 'low')).toBeUndefined();
    expect(view({ applied: true }).held).toBeUndefined();
  });

  test('malformed values are dropped instead of shown', () => {
    const v = view({ confidence: 'high', reason: 3, parameters: ['x'], evidence: [null, 'x', { label: 'A' }, { key: 'history', value: '7.0 days' }] });
    expect(v.confidence).toBeUndefined();
    expect(v.reason).toBeUndefined();
    expect(v.evidence).toEqual([{ label: 'history', value: '7.0 days', unknown: false }]);
    expect(view({ confidence: 140 }).confidence).toBe(100);
  });
});

describe('ProfileRecommendationCard', () => {
  test('shows the pattern, the confidence, the reason and the evidence', () => {
    const t = text();
    expect(t).toContain('Usage pattern Seasonal');
    expect(t).toMatch(/Pattern confidence 92 ?%/);
    expect(t).toContain(PROFILE_RECOMMENDATION.reason);
    expect(t).toContain('24h autocorrelation of CPU usage of container app 0.87');
    expect(t).toMatch(/In use balanced percentile requests buffer 20% · limits buffer 30% Recommended dsp max change 50%/);
  });

  test('a signal without metrics is not shown as a value', () => {
    expect(text({ evidence: [{ key: 'oomKills', label: 'OOM kills', value: 'unknown' }] })).toContain('OOM kills no metrics');
  });

  test('a pattern of a newer server is shown as sent', () => {
    expect(text({ pattern: 'weekendOnly' })).toContain('Usage pattern weekendOnly');
  });
});
