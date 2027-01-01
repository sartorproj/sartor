import { useEffect, useRef } from 'react';

/** Names the browser tab after the title of the page. Goes to its `h1`. */
export function useTitle() {
  const ref = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    const text = ref.current?.textContent?.trim();
    document.title = text ? `${text} · Sartor` : 'Sartor';
  });
  return ref;
}
