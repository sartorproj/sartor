import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import type { TailoringSummary } from '@/lib/api';
import { TailoringStatusCell } from './TailoringStatusCell';

const cell = (overrides: Partial<TailoringSummary>) =>
  renderToStaticMarkup(
    <TailoringStatusCell
      tailoring={{
        name: 'example-api',
        namespace: 'apps',
        targetKind: 'Deployment',
        targetName: 'example-api',
        paused: false,
        targetFound: true,
        vpaDetected: false,
        containerCount: 1,
        readyCondition: 'True',
        ...overrides,
      }}
    />,
  );
const text = (html: string) => html.replace(/<[^>]*>/g, '').trim();

describe('TailoringStatusCell', () => {
  const cause = { notReadyReason: 'TargetNotFound', notReadyMessage: 'target workload not found: deployments.apps "example-api" not found' };

  test('shows why a Tailoring is not ready, with the message for the mouse, the keyboard and screen readers', () => {
    const html = cell({ readyCondition: 'False', targetFound: false, ...cause });
    expect(text(html)).toBe(`Not ReadyTargetNotFound: ${cause.notReadyMessage.replaceAll('"', '&quot;')}`);
    expect(html).toContain(`title="${cause.notReadyMessage.replaceAll('"', '&quot;')}"`);
    expect(html).toContain('tabindex="0"');
  });

  test('shows the reason next to Paused', () => {
    expect(text(cell({ paused: true, readyCondition: 'False', ...cause }))).toStartWith('PausedTargetNotFound');
    expect(text(cell({ paused: true }))).toBe('Paused');
  });

  test.each([
    ['ready', { readyCondition: 'True' }, 'Ready'],
    ['not ready', { readyCondition: 'False' }, 'Not Ready'],
    ['never analyzed', { readyCondition: '' }, 'Not Ready'],
    ['a missing target that is still reported as ready', { readyCondition: 'True', targetFound: false }, 'Ready'],
  ])('looks as before on a server that sends no reason: %s', (_, overrides, shown) => {
    expect(text(cell(overrides))).toBe(shown);
  });

  test('ignores a reason that is empty or not text, or that comes with a ready Tailoring', () => {
    expect(text(cell({ readyCondition: 'False', notReadyReason: ' ', notReadyMessage: 'x' }))).toBe('Not Ready');
    expect(text(cell({ readyCondition: 'False', notReadyReason: { a: 1 } as unknown as string }))).toBe('Not Ready');
    expect(text(cell({ readyCondition: 'True', ...cause }))).toBe('Ready');
  });

  test('shows a reason without a message, and escapes markup', () => {
    const html = cell({ readyCondition: 'False', notReadyReason: 'WriteBackFailed' });
    expect(text(html)).toBe('Not ReadyWriteBackFailed');
    expect(html).not.toContain('tabindex');
    expect(cell({ readyCondition: 'False', notReadyReason: 'WriteBackFailed', notReadyMessage: '<img src=x>' })).not.toContain('<img');
  });
});
