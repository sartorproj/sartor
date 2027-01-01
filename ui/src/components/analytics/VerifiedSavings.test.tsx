import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { EndpointUnavailableError, normalizeVerifiedSavings, type VerifiedSavingsReport } from '@/lib/api';
import type { QueryView } from '@/lib/analytics';
import { VERIFIED_SAVINGS_RESPONSE } from '@/lib/serverContract.fixtures';
import { VerifiedSavings } from './VerifiedSavings';

const DATA = VERIFIED_SAVINGS_RESPONSE.data;
const html = (query: Partial<QueryView<VerifiedSavingsReport>>) =>
  renderToStaticMarkup(
    <MemoryRouter>
      <VerifiedSavings query={{ isLoading: false, error: null, ...query } as QueryView<VerifiedSavingsReport>} />
    </MemoryRouter>,
  );
const text = (raw: unknown) => html({ data: normalizeVerifiedSavings(raw) }).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ');
const [OBSERVING, VERIFIED] = DATA.changes;

describe('VerifiedSavings', () => {
  test('shows what verified changes saved', () => {
    const shown = text(DATA);
    expect(shown).toContain('CPU requests saved 1.5 cores');
    expect(shown).toContain('Memory requests saved 0.75 GiB');
    expect(shown).toMatch(/Cost saved 4[67][^ ]* \/ month/);
    expect(shown).toContain('Verified changes 1 of 2 merged');
    expect(shown).toContain('All 2 Verified 1 Observing 1');
    expect(shown).toContain('PR #14');
    expect(shown).toContain(VERIFIED.message);
  });

  test('a decrease is green, an increase amber, and an unverified change neither', () => {
    const cell = (change: object) => html({ data: normalizeVerifiedSavings({ changes: [change] }) }).split('<tbody>')[1];
    expect(cell(VERIFIED)).toContain('text-good" title="What is still in place">1.5 cores');
    expect(cell({ ...VERIFIED, cpuCores: -1.5 })).toContain('text-warn" title="What is still in place">−1.5 cores');
    expect(cell(OBSERVING)).toContain('text-muted-foreground" title="What was written; not part of the total">2.0 cores');
  });

  test('an unknown size is a dash, not zero', () => {
    const shown = text({ totals: {}, changes: [{ ...VERIFIED, cpuCores: undefined, memoryGiB: undefined }] });
    expect(shown).toContain('1 of unknown size');
    expect(shown).toMatch(/— — $/);
  });

  test('shows no cost without prices', () => {
    expect(text({ ...DATA, totals: { cpuCores: 1.5, memoryGiB: 0.75 }, pricing: undefined })).not.toContain('Cost saved');
  });

  test('is left out on servers without it', () => {
    expect(html({ error: new EndpointUnavailableError() })).toBe('');
  });

  test('explains an empty list and reports an error', () => {
    expect(text({ totals: {}, counts: {}, changes: [] })).toContain('--track-pull-requests');
    expect(html({ error: new Error('boom') })).toContain('boom');
  });

  test('only web links become links', () => {
    expect(html({ data: normalizeVerifiedSavings({ changes: [{ ...VERIFIED, prUrl: 'javascript:alert(1)' }] }) })).not.toContain('javascript:');
  });
});
