import { describe, expect, test } from 'bun:test';
import {
  analysisHealth,
  clusterLabel,
  describeAnalysis,
  formatPercent,
  percentOf,
  UNNAMED_CLUSTER_LABEL,
} from './analytics';
import type { TailoringSummary } from './api';

describe('formatPercent', () => {
  test.each([
    [undefined, '—'],
    [NaN, '—'],
    [Infinity, '—'],
    [0, '0%'],
    [-0, '0%'],
    [12.5, '12.5%'],
    [-4.854, '-4.9%'],
    [0.01, '< 0.1%'],
    [-0.01, '> -0.1%'],
    [100, '100%'],
    [-350, '-350%'],
    [12345.67, '12,345.7%'],
  ])('%p -> %s', (value, expected) => {
    expect(formatPercent(value)).toBe(expected);
  });
});

describe('percentOf', () => {
  test('is undefined for a zero, negative or unknown total', () => {
    expect(percentOf(5, 0)).toBeUndefined();
    expect(percentOf(5, -1)).toBeUndefined();
    expect(percentOf(5, undefined)).toBeUndefined();
    expect(percentOf(NaN, 10)).toBeUndefined();
    expect(percentOf(-20, 400)).toBe(-5);
  });
});

describe('clusterLabel', () => {
  test('labels a cluster without a name', () => {
    expect(clusterLabel('')).toBe(UNNAMED_CLUSTER_LABEL);
    expect(clusterLabel('  ')).toBe(UNNAMED_CLUSTER_LABEL);
    expect(clusterLabel('example-cluster')).toBe('example-cluster');
  });
});

const NOW = new Date('2026-01-01T12:00:00Z');

const tailoring = (overrides: Partial<TailoringSummary> = {}): TailoringSummary => ({
  name: 'example-app',
  namespace: 'example-namespace',
  targetKind: 'Deployment',
  targetName: 'example-app',
  paused: false,
  targetFound: true,
  vpaDetected: false,
  containerCount: 1,
  readyCondition: 'True',
  ...overrides,
});

describe('describeAnalysis', () => {
  test('a Tailoring without any condition or analysis is pending', () => {
    expect(describeAnalysis(tailoring(), NOW)).toEqual({
      kind: 'pending',
      lastAnalysis: undefined,
      reason: undefined,
      message: undefined,
      consecutiveFailures: 0,
      nextAnalysis: undefined,
    });
  });

  test('a past analysis without a condition counts as analyzed', () => {
    const d = describeAnalysis(tailoring({ lastAnalysis: '2026-01-01T11:00:00Z' }), NOW);
    expect(d.kind).toBe('analyzed');
    expect(d.lastAnalysis).toEqual(new Date('2026-01-01T11:00:00Z'));
  });

  test('a false Analyzed condition is failing, even after an earlier analysis', () => {
    const d = describeAnalysis(
      tailoring({ lastAnalysis: '2026-01-01T11:00:00Z', analyzedCondition: 'False', analyzedReason: 'PrometheusError' }),
      NOW,
    );
    expect(d.kind).toBe('failing');
    expect(d.reason).toBe('PrometheusError');
  });

  test('FitProfileFallback on a true Analyzed condition is a warning, not a failure', () => {
    const d = describeAnalysis(
      tailoring({
        lastAnalysis: '2026-01-01T11:00:00Z',
        analyzedCondition: 'True',
        analyzedReason: 'FitProfileFallback',
        analyzedMessage: 'Resource analysis completed with a fallback: unknown strategy',
      }),
      NOW,
    );
    expect(d.kind).toBe('warning');
    expect(d.reason).toBe('FitProfileFallback');
  });

  test('InvalidAnalysisWindow is a warning with the message of the server', () => {
    const message = 'Resource analysis completed with a fallback: spec.analysisWindow "7d" is not a valid duration.';
    const d = describeAnalysis(tailoring({ lastAnalysis: '2026-01-01T11:00:00Z', analyzedCondition: 'True', analyzedReason: 'InvalidAnalysisWindow', analyzedMessage: message }), NOW);
    expect(d).toMatchObject({ kind: 'warning', reason: 'InvalidAnalysisWindow', message });
  });

  test.each([
    [false, 'TargetNotFound'],
    [true, 'Unknown'],
  ])('a failure before the analysis is not hidden by the last successful one (target found: %p)', (targetFound, reason) => {
    const d = describeAnalysis(
      tailoring({ lastAnalysis: '2026-01-01T11:00:00Z', analyzedCondition: 'True', analyzedReason: 'AnalysisComplete', analyzedMessage: 'Resource analysis completed', targetFound, consecutiveFailures: 2 }),
      NOW,
    );
    expect(d).toMatchObject({ kind: 'failing', reason });
    expect(d.message).not.toContain('completed');
  });

  test('a failure before the analysis uses the reason and message of the server when it sends them', () => {
    const failed = tailoring({ analyzedCondition: 'True', analyzedReason: 'AnalysisComplete', readyCondition: 'False', consecutiveFailures: 2 });
    const cause = { notReadyReason: 'AtelierNotFound', notReadyMessage: 'no Atelier found' };
    expect(describeAnalysis({ ...failed, ...cause }, NOW)).toMatchObject({ kind: 'failing', reason: 'AtelierNotFound', message: 'no Atelier found' });
    const withoutMessage = describeAnalysis({ ...failed, notReadyReason: 'AtelierNotFound' }, NOW);
    expect(withoutMessage).toMatchObject({ reason: 'AtelierNotFound', message: 'The last analysis failed. Open the workload to see why.' });
  });

  test('a target that went missing after a failed analysis is the current reason', () => {
    const d = describeAnalysis(
      tailoring({ analyzedCondition: 'False', analyzedReason: 'NoMetrics', readyCondition: 'False', targetFound: false, notReadyReason: 'TargetNotFound', notReadyMessage: 'target not found', consecutiveFailures: 2 }),
      NOW,
    );
    expect(d).toMatchObject({ kind: 'failing', reason: 'TargetNotFound', message: 'target not found' });
  });

  test('a write-back failure is not a failed analysis', () => {
    const d = describeAnalysis(tailoring({ analyzedCondition: 'True', analyzedReason: 'AnalysisComplete', readyCondition: 'False', notReadyReason: 'WriteBackFailed' }), NOW);
    expect(d).toMatchObject({ kind: 'analyzed', reason: 'AnalysisComplete' });
  });

  test('an Unknown Analyzed condition without an analysis is pending', () => {
    expect(describeAnalysis(tailoring({ analyzedCondition: 'Unknown', analyzedReason: 'Reconciling' }), NOW).kind).toBe('pending');
  });

  test('a failing Tailoring without a reason reports Unknown', () => {
    expect(describeAnalysis(tailoring({ analyzedCondition: 'False' }), NOW).reason).toBe('Unknown');
  });

  test.each([
    ['2026-01-01T12:05:00Z', false],
    ['2026-01-01T11:55:00Z', true],
    ['2026-01-01T12:00:00Z', true],
  ])('next analysis at %s is overdue: %p', (time, overdue) => {
    const d = describeAnalysis(tailoring({ analyzedCondition: 'False', analyzedReason: 'TargetNotFound', nextAnalysisTime: time }), NOW);
    expect(d.nextAnalysis).toEqual({ at: new Date(time), overdue });
  });

  test('an unparseable lastAnalysis is ignored', () => {
    expect(describeAnalysis(tailoring({ lastAnalysis: 'yesterday' }), NOW).kind).toBe('pending');
  });
});

describe('analysisHealth', () => {
  test('counts analyzed, pending and failing per reason', () => {
    const health = analysisHealth(
      [
        tailoring({ lastAnalysis: '2026-01-01T11:00:00Z' }),
        tailoring({ analyzedCondition: 'True' }),
        tailoring(),
        tailoring({ analyzedCondition: 'False', analyzedReason: 'TargetNotFound' }),
        tailoring({ analyzedCondition: 'False', analyzedReason: 'TargetNotFound' }),
        tailoring({ analyzedCondition: 'False', analyzedReason: 'PrometheusError' }),
        tailoring({ analyzedCondition: 'False' }),
        tailoring({ analyzedCondition: 'True', analyzedReason: 'FitProfileFallback' }),
      ],
      NOW,
    );
    expect(health).toEqual({
      analyzed: 2,
      warning: 1,
      pending: 1,
      failing: 4,
      warningByReason: [{ reason: 'FitProfileFallback', count: 1 }],
      failingByReason: [
        { reason: 'TargetNotFound', count: 2 },
        { reason: 'PrometheusError', count: 1 },
        { reason: 'Unknown', count: 1 },
      ],
    });
  });

  test('handles no Tailorings', () => {
    expect(analysisHealth([], NOW)).toEqual({ analyzed: 0, warning: 0, pending: 0, failing: 0, warningByReason: [], failingByReason: [] });
  });
});
