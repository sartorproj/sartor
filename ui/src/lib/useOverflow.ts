import { useEffect, useRef, useState, type RefObject } from 'react';

/** For an element that scrolls: it can be reached with the keyboard while something is out of sight, and is no extra stop otherwise. */
export function useOverflow<T extends HTMLElement>(): { ref: RefObject<T | null>; tabIndex: 0 | undefined } {
  const ref = useRef<T>(null);
  const [overflows, setOverflows] = useState(false);
  useEffect(() => {
    const element = ref.current;
    if (!element || typeof ResizeObserver === 'undefined') return;
    const check = () => setOverflows(element.scrollWidth > element.clientWidth || element.scrollHeight > element.clientHeight);
    const observer = new ResizeObserver(check);
    observer.observe(element);
    for (const child of element.children) observer.observe(child);
    return () => observer.disconnect();
  }, []);
  return { ref, tabIndex: overflows ? 0 : undefined };
}
