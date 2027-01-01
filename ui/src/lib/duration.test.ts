import { expect, test } from 'bun:test';
import { durationText } from './duration';
import { featureLabel } from './featureLabels';
import { plural, pluralCount } from './format';

test('durations of Go in words', () => {
  const words = ['168h0m0s', '168h', '7d', '1w', '24h0m0s', '1d', '48h', '1h', '90m', '1h30m0s', '1m'].map(durationText);
  expect(words).toEqual(['7 days', '7 days', '7 days', '7 days', '24 hours', '24 hours', '2 days', '1 hour', '90 minutes', '90 minutes', '1 minute']);
});

test('what is no duration in whole minutes stays as it was sent', () => {
  for (const text of ['', 'soon', '0s', '0h', '30s', '90s', '-1h', '1.5h', 'h', '168']) expect(durationText(text)).toBe(text);
});

test('the plural of words', () => {
  expect(['Strategy', 'Policy', 'Status', 'Branch', 'Cluster', 'Day', 'Box'].map(plural)).toEqual(['Strategies', 'Policies', 'Statuses', 'Branches', 'Clusters', 'Days', 'Boxes']);
  expect([pluralCount(1, 'policy'), pluralCount(2, 'policy')]).toEqual(['1 policy', '2 policies']);
});

test('features have names, also those of newer servers', () => {
  expect(['signIn', 'messages', 'approvals', 'someNewThing', 'constructor', ''].map(featureLabel)).toEqual(['Sign-in for people', 'Messages to Slack and Teams', 'Approval of changes', 'Some new thing', 'Constructor', '']);
});
