import { useEffect, type RefObject } from 'react';

function blocksShortcut(): boolean {
  const el = document.activeElement;
  if (!el) return false;
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) return true;
  if ((el as HTMLElement).isContentEditable) return true;
  if (el.closest('[role=dialog],[data-radix-dialog-content]')) return true;
  return false;
}

/** J/K move focus between row buttons; Enter follows the focused link. */
export function useHomeKeyboard(listRef: RefObject<HTMLElement | null>, rowSelector: string, onEnter: (el: HTMLElement) => void) {
  useEffect(() => {
    const root = listRef.current;
    if (!root) return;
    const onKey = (e: KeyboardEvent) => {
      if (blocksShortcut()) return;
      if (e.key !== 'j' && e.key !== 'J' && e.key !== 'k' && e.key !== 'K' && e.key !== 'Enter') return;
      const rows = [...root.querySelectorAll<HTMLElement>(rowSelector)];
      if (rows.length === 0) return;
      const i = rows.findIndex((r) => r === document.activeElement);
      if (e.key === 'Enter' && i >= 0) {
        e.preventDefault();
        onEnter(rows[i]!);
        return;
      }
      if (e.key === 'j' || e.key === 'J') {
        e.preventDefault();
        const next = rows[Math.min(rows.length - 1, i < 0 ? 0 : i + 1)]!;
        next.focus();
        next.scrollIntoView({ block: 'nearest' });
      }
      if (e.key === 'k' || e.key === 'K') {
        e.preventDefault();
        const prev = rows[Math.max(0, i < 0 ? 0 : i - 1)]!;
        prev.focus();
        prev.scrollIntoView({ block: 'nearest' });
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [listRef, rowSelector, onEnter]);
}