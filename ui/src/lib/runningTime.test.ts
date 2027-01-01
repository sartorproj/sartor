import { describe, expect, test } from 'bun:test';
import { averagePodsText, formatRunningTime, replicasOrTime } from './runningTime';

const H = 3600;

describe('formatRunningTime', () => {
  test.each([
    [0, '0s'],
    [0.4, '<1s'],
    [7, '7s'],
    [59, '59s'],
    [60, '1m'],
    [90, '1m 30s'],
    [599, '9m 59s'],
    [600, '10m'],
    [3599, '1h'],
    [8 * H + 20 * 60, '8h 20m'],
    [24 * H, '24h'],
    [37 * H, '37h'],
    [100 * H - 1, '100h'],
    [1234 * H, '1,234h'],
    [123456 * H, '123.5Kh'],
  ])('%p seconds are %p', (seconds, text) => expect(formatRunningTime(seconds)).toBe(text));
});

test('the average number of pods can be far below or above one', () => {
  expect(averagePodsText(7)).toBe('<0.001 pods on average');
  expect(averagePodsText(12 * H)).toBe('0.50 pods on average');
  expect(averagePodsText(240 * H)).toBe('10.0 pods on average');
  expect(averagePodsText(0)).toContain('nothing to save');
});

describe('replicasOrTime', () => {
  test('a job has its running time, also when that is zero', () => {
    expect(replicasOrTime({ kind: 'CronJob', replicas: null, podSecondsPerDay: 30000 })).toEqual({ text: '8h 20m/day', title: '0.35 pods on average' });
    expect(replicasOrTime({ kind: 'Job', replicas: 0, podSecondsPerDay: 0 }).text).toBe('0s/day');
  });

  test('a kind of its own that runs to completion does too', () => {
    expect(replicasOrTime({ kind: 'Workflow', replicas: null, podSecondsPerDay: 60 }).text).toBe('1m/day');
  });

  test('an unknown running time is not zero', () => {
    for (const replicas of [0, null]) expect(replicasOrTime({ kind: 'ScaledJob', replicas })).toEqual({ text: '—', title: 'Not known how long its pods run' });
  });

  test('other kinds keep their replicas', () => {
    expect(replicasOrTime({ kind: 'Deployment', replicas: 1200 })).toEqual({ text: '1,200' });
    expect(replicasOrTime({ kind: 'Deployment', replicas: 0 })).toEqual({ text: '0' });
    expect(replicasOrTime({ kind: 'Deployment', replicas: null })).toEqual({ text: '—' });
  });
});
