import { expect, test } from 'bun:test';
import { REFUSED, TOO_LARGE } from '@/mocks/trouble';
import { serverText } from './serverText';

test('a metrics backend over its limit is one sentence, with all it said behind it', () => {
  expect(serverText(TOO_LARGE)).toEqual({ short: 'A query needs more memory than the metrics backend allows.', full: TOO_LARGE });
  expect(serverText(REFUSED)).toEqual({ short: 'The metrics backend refused a query without a reason (HTTP 422).', full: REFUSED });
});

test('short texts stay, and others are cut between words', () => {
  expect(serverText('  The token\nhas expired. ')).toEqual({ short: 'The token has expired.' });
  expect(serverText('')).toEqual({ short: '' });
  const long = 'The repository was not found. '.repeat(20);
  const { short, full } = serverText(long);
  expect(short).toMatch(/^The repository was .*\w…$/);
  expect(short.length).toBeLessThanOrEqual(200);
  expect(full).toBe(long.trim());
  expect(serverText('x'.repeat(5000)).short.length).toBeLessThanOrEqual(200);
  // Another reason with the same status isn't called a lack of memory.
  expect(serverText(`metrics query failed: client error: 422: ${'invalid parameter '.repeat(20)}`).short).toStartWith('metrics query failed');
});
