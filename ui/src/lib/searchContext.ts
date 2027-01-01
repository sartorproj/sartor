import { createContext, useContext } from 'react';

/** Opens the search. Undefined where there is none, as in tests of single pages. */
export const SearchContext = createContext<(() => void) | undefined>(undefined);

export const useOpenSearch = () => useContext(SearchContext);

const onMac = () => typeof navigator !== 'undefined' && /Mac|iPhone|iPad/.test(navigator.platform);

export const searchKeys = () => (onMac() ? '⌘K' : 'Ctrl K');

/** Only the key of the system: on a Mac, Ctrl+K deletes to the end of the line. */
export const isSearchKey = (e: KeyboardEvent) => e.key.toLowerCase() === 'k' && !e.shiftKey && !e.altKey && (onMac() ? e.metaKey && !e.ctrlKey : e.ctrlKey && !e.metaKey);
