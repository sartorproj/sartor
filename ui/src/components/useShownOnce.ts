import { useEffect, useState } from 'react';
import { flushSync } from 'react-dom';

/**
 * For a page with a secret that the server never shows again: is true once it has to be empty. Asks before it is
 * left, as long as the secret is `useful`.
 */
export function useShownOnce(useful = true): boolean {
  useEffect(() => {
    if (!useful) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [useful]);
  // Browsers keep a page they leave, and would show the secret again on the way back.
  const [left, setLeft] = useState(false);
  useEffect(() => {
    const leave = () => flushSync(() => setLeft(true));
    const back = (event: PageTransitionEvent) => event.persisted && window.location.reload();
    window.addEventListener('pagehide', leave);
    window.addEventListener('pageshow', back);
    return () => {
      window.removeEventListener('pagehide', leave);
      window.removeEventListener('pageshow', back);
    };
  }, []);
  return left;
}
