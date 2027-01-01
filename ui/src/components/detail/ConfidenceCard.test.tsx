import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { ConfidenceCell } from '@/components/TailoringSizing';
import type { Tailoring, TailoringSummary } from '@/lib/api';
import { confidenceWarning, listConfidence, recommendationConfidence } from '@/lib/confidence';
import { RECOMMENDATION_CONFIDENCE } from '@/lib/serverContract.fixtures';
import { ConfidenceCard } from './ConfidenceCard';

const view = (confidence: unknown) => recommendationConfidence({ status: { lastAnalysis: { confidence } } } as unknown as Pick<Tailoring, 'status'>);
const text = (node: React.ReactNode) => renderToStaticMarkup(node).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();
const card = (confidence: unknown) => text(<ConfidenceCard view={view(confidence)!} />);
const summary = (overrides: Partial<TailoringSummary>) => ({ name: 'example-api', namespace: 'apps', ...overrides }) as TailoringSummary;

describe('recommendationConfidence', () => {
  test('is missing on an older server and before the first scored analysis', () => {
    for (const raw of [undefined, null, {}, 'low', { level: 'low' }]) expect(view(raw)).toBeUndefined();
    expect(confidenceWarning(undefined)).toEqual([]);
  });

  test('reads the documented response', () => {
    const v = view(RECOMMENDATION_CONFIDENCE)!;
    expect(v).toMatchObject({ score: 32, label: 'Low', tone: 'warn', held: true });
    expect(v.reasons.map((r) => [r.title, r.impact])).toEqual([['Quieter than usual', 50], ['Recent rollout', 18]]);
    expect(v.windows.map((w) => w.label)).toEqual(['last 7 days', 'last 30 days']);
    expect(v.containers).toEqual([{ name: 'app', values: [['150m', '210m', '300Mi', '320Mi'], ['300m', '415m', '310Mi', '330Mi']] }]);
  });

  test('a score of 0 is a score', () => {
    expect(view({ score: 0, level: 'low' })).toMatchObject({ score: 0, held: true });
    expect(card({ score: 0, level: 'low' })).toContain('0 of 100');
  });

  test('missing values are unknown, not zero', () => {
    const v = view({ ...RECOMMENDATION_CONFIDENCE, windows: [{ window: '168h0m0s', containers: [{ name: 'app', p95CPU: '0' }] }, { window: '720h0m0s' }] })!;
    expect(v.containers[0].values).toEqual([['0', undefined, undefined, undefined], [undefined, undefined, undefined, undefined]]);
  });
});

describe('ConfidenceCard', () => {
  test('a low score says that decreases are on hold and increases are not', () => {
    const t = card(RECOMMENDATION_CONFIDENCE);
    expect(t).toContain('Recommendation confidence');
    expect(t).toContain('Decreases are on hold');
    expect(t).toContain('until the score is at least 50. Increases are still written');
    expect(t).toContain('apply_recommendations');
    expect(confidenceWarning(view(RECOMMENDATION_CONFIDENCE))[0].title).toContain('32 of 100');
  });

  test('a medium or high score holds nothing', () => {
    const t = card({ score: 90, level: 'high' });
    expect(t).not.toContain('on hold');
    expect(t).toContain('nothing lowered it');
    expect(t).not.toContain('Usage of the busiest pod');
    expect(confidenceWarning(view({ score: 50, level: 'medium' }))).toEqual([]);
  });

  test('shows the message of a code it does not know', () => {
    const t = card({ score: 70, level: 'medium', reasons: [{ code: 'NewCode', message: 'Something new.', impact: 30 }] });
    expect(t).toContain('Something new.');
    expect(t).not.toContain('NewCode');
    expect(card({ score: 70, level: 'medium', reasons: [{ code: 'NewCode', impact: 1 }] })).toContain('NewCode −1 point');
  });

  test('says when there is no longer window', () => {
    const [window] = RECOMMENDATION_CONFIDENCE.windows;
    expect(card({ score: 90, level: 'high', windows: [window] })).toContain('no usage from a longer window');
  });
});

describe('ConfidenceCell', () => {
  test('shows the score, and that decreases are on hold when it is low', () => {
    expect(text(<ConfidenceCell tailoring={summary({ confidenceScore: 0, confidenceLevel: 'low' })} />)).toBe('Low 0 decreases on hold');
    expect(text(<ConfidenceCell tailoring={summary({ confidenceScore: 84, confidenceLevel: 'high' })} />)).toBe('High 84');
  });

  test('has nothing without a score; the confidence of the profile is another one', () => {
    expect(listConfidence(summary({ profileConfidence: 92 }))).toBeUndefined();
    expect(text(<ConfidenceCell tailoring={summary({})} />)).toBe('-');
  });
});
