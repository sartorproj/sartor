import type { ComponentType } from 'react';
import type { LucideIcon } from 'lucide-react';
import type { ServerState } from '@/lib/server';
import type { WorkloadRef } from '@/lib/paths';
import type { TimelineEvent, TimelineGap } from '@/lib/timeline';
import type { Tone } from '@/lib/format';

/*
 * What a part of the UI adds to it. Each has its own folder with one `area.ts`, and nothing outside
 * the folder knows its pages. How to add one is in docs/development.md, under "Adding a page".
 */

/** Loads a page when it is opened: `() => import('./Alerts')`. */
export type LoadPage = () => Promise<{ default: ComponentType }>;

export type NavGroup = 'optimise' | 'respond' | 'manage' | 'setup';

export interface AreaTab {
  to: string;
  label: string;
  /** Other names people may look for. */
  words?: string[];
  shown?: (server: ServerState) => boolean;
}

export interface AreaNav {
  /** None for Home, which is above the groups. */
  group?: NavGroup;
  label: string;
  icon: LucideIcon;
  to: string;
  /** Other names people may look for, also those of older versions. */
  words?: string[];
  /**
   * Pages beside each other, the one at `to` first. They are shown below the title, and only on these
   * pages. An area with one page has none. Where `shown` hides the first, the area leads to the next, and
   * where it hides all, the area isn't in the navigation.
   */
  tabs?: AreaTab[];
  /** How much waits for this person, at the link and on phones also at "More". */
  count?: AreaCount;
}

/** Only for what somebody has to do. A number that is just large belongs on the page. */
export interface AreaCount {
  /** What follows the number for screen readers: "waiting for your approval". */
  what: string;
  /** When there is nothing to ask for: the server is too old, or the caller may not do it. */
  shown?: (server: ServerState) => boolean;
  /**
   * For the picked clusters; none means all. Asked every minute, and again after something invalidates
   * `['v2', 'nav-count', <id of the area>]`. Nothing is shown at 0, while it loads and when it fails.
   */
  load: (clusters: string[]) => Promise<number>;
}

/** Something that needs a person, on Home. */
export interface AttentionItem {
  id: string;
  /** "checkout-api runs out of memory" */
  title: string;
  /** Where, since when, and what is known: "prod-east, shop. Firing for 18 minutes." */
  text: string;
  tone: Extract<Tone, 'bad' | 'warn'>;
  /** Since when, in milliseconds; the newest is first among those of a tone. */
  since?: number;
  action: { label: string; to: string };
}

export interface AttentionSource {
  id: string;
  /** For the note when it can't be read: "the alerts". */
  what: string;
  shown?: (server: ServerState) => boolean;
  /** For the picked clusters; none means all. */
  load: (clusters: string[]) => Promise<AttentionItem[]>;
}

/** A row on the timeline of a workload. */
export interface TimelineSource {
  id: string;
  /** "Alerts" */
  label: string;
  /** Whether there is a row at all. Not when the server is too old to know such events. */
  shown?: (server: ServerState) => boolean;
  /**
   * Why there can't be events though the server knows them, as "No service mesh is connected"; the row
   * then says so. Only asked when the row is shown.
   */
  missing?: (server: ServerState) => string | undefined;
  /** Times in milliseconds. Gaps are where nobody was watching: never leave them out. */
  load: (workload: WorkloadRef, from: number, to: number) => Promise<{ events: TimelineEvent[]; gaps?: TimelineGap[] }>;
}

/** A tab on the page of a workload. */
export interface WorkloadTab {
  /** The last part of the address. */
  path: string;
  label: string;
  shown?: (server: ServerState) => boolean;
  load: () => Promise<{ default: ComponentType<{ workload: WorkloadRef }> }>;
}

export interface Area {
  id: string;
  /** None as long as there is nothing to open. */
  nav?: AreaNav;
  /**
   * Whether it is in the navigation: the server has the feature, and the caller may use it. The pages
   * open nevertheless, because links to them can be shared, and say what is missing.
   */
  shown?: (server: ServerState) => boolean;
  /** Addresses as React Router reads them. Absolute, and each only once in the whole UI. */
  routes: Record<string, LoadPage>;
  /** Old addresses and where they lead now. The query and the hash stay. */
  redirects?: Record<string, string>;
  /** Data for pages of other areas, which draw it. */
  attention?: AttentionSource[];
  timeline?: TimelineSource[];
  workloadTabs?: WorkloadTab[];
}
