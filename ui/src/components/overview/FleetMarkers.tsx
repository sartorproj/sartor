import { ExternalLink, GitMerge } from 'lucide-react';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { changeRequestLabel, formatDay, labelAlign, labelledMarkers, markerLabel, markerTone, type FleetMarker } from '@/lib/fleet';
import { formatCount, formatSignedAmount, TONE_TEXT, type Tone } from '@/lib/format';
import { cn } from '@/lib/utils';
import { tailoringName } from '@/lib/paths';
import { Changes } from './Changes';
import { PLOT_RIGHT, Y_AXIS_WIDTH } from './plot';
import { TailoringLink } from '../TailoringLink';

const MAX_MENU_EVENTS = 20;

const DOT: Record<Tone, string> = {
  good: 'border-good bg-good/20 text-good',
  warn: 'border-warn bg-warn/20 text-warn',
  bad: 'border-bad bg-bad/20 text-bad',
  info: 'border-info bg-info/20 text-info',
  neutral: 'border-subtle bg-muted text-muted-foreground',
};

const LABEL_POSITION = { start: 'left-0', center: 'left-1/2 -translate-x-1/2', end: 'right-0' };

function MarkerMenu({ marker }: { marker: FleetMarker }) {
  const shown = marker.events.slice(0, MAX_MENU_EVENTS);
  const rest = marker.events.length - shown.length;
  return (
    <DropdownMenuContent align="center" className="max-h-80 max-w-[34rem]">
      <DropdownMenuLabel className="text-xs">
        {formatDay(marker.time)}: {markerLabel(marker)}
      </DropdownMenuLabel>
      <DropdownMenuSeparator />
      {shown.map((e, i) => (
        <div key={i} className="flex items-center gap-1">
          <DropdownMenuItem asChild className="min-w-0 flex-1 cursor-pointer text-xs">
            <TailoringLink of={e}>
              <span className="min-w-0 flex-1 truncate font-medium">
                {tailoringName(e)}
              </span>
              <span className="ml-3 shrink-0 font-mono text-xs text-muted-foreground">
                {e.cpuCores === undefined && e.memoryGiB === undefined ? (
                  'size unknown'
                ) : (
                  <Changes sizes={[{ change: e.cpuCores, unit: 'cores' }, { change: e.memoryGiB, unit: 'GiB' }].filter(({ change }) => change !== undefined)} format={formatSignedAmount} />
                )}
              </span>
            </TailoringLink>
          </DropdownMenuItem>
          {e.url && (
            <DropdownMenuItem asChild className="cursor-pointer font-mono text-xs">
              <a href={e.url} target="_blank" rel="noreferrer">
                {changeRequestLabel(e)}
                <ExternalLink className="!size-3 text-muted-foreground" />
              </a>
            </DropdownMenuItem>
          )}
        </div>
      ))}
      {rest > 0 && <p className="px-2 py-1.5 text-xs text-muted-foreground">And {formatCount(rest)} smaller ones, which are under All changes.</p>}
    </DropdownMenuContent>
  );
}

export interface FleetMarkersProps {
  markers: FleetMarker[];
  from: number;
  to: number;
  /** The marker whose menu is open, so that the charts can stress its line. */
  onActive: (marker: FleetMarker | undefined) => void;
}

/** The merges on the time axis of the charts. Buttons instead of chart shapes, so they work with the keyboard. */
export function FleetMarkers({ markers, from, to, onActive }: FleetMarkersProps) {
  if (markers.length === 0 || to <= from) return null;
  const labelled = labelledMarkers(markers, from, to);
  const [largest] = labelled;
  return (
    <div role="group" aria-label="Merged changes on the time axis" className="relative h-10" style={{ marginLeft: Y_AXIS_WIDTH, marginRight: PLOT_RIGHT }}>
      {markers.map((m) => {
        const share = (m.time - from) / (to - from);
        const tone = markerTone(m);
        const label = markerLabel(m);
        const count = m.events.length;
        const name = `${formatDay(m.time)}: ${count === 1 ? `${tailoringName(m.events[0])} merged, ` : ''}${label}`;
        return (
          <DropdownMenu key={m.time} onOpenChange={(open) => onActive(open ? m : undefined)}>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                title={name}
                className="group absolute bottom-0 -translate-x-1/2 rounded focus:outline-none"
                style={{ left: `${share * 100}%` }}
              >
                <span className="sr-only">{name}</span>
                {labelled.has(m) && (
                  <span
                    aria-hidden
                    className={cn(
                      'absolute bottom-full mb-0.5 whitespace-nowrap font-mono text-xs font-semibold leading-4',
                      LABEL_POSITION[labelAlign(share)],
                      m !== largest && 'hidden lg:block',
                      TONE_TEXT[tone],
                    )}
                  >
                    {label}
                  </span>
                )}
                <span
                  aria-hidden
                  className={cn(
                    'grid h-[18px] min-w-[18px] place-items-center rounded-full border px-0.5 font-mono text-xs font-semibold leading-none ring-offset-1 ring-offset-card group-hover:ring-1 group-hover:ring-foreground/50 group-focus-visible:ring-2 group-focus-visible:ring-ring group-data-[state=open]:ring-2 group-data-[state=open]:ring-foreground/60',
                    DOT[tone],
                  )}
                >
                  {count === 1 ? <GitMerge className="h-2.5 w-2.5" /> : formatCount(count)}
                </span>
              </button>
            </DropdownMenuTrigger>
            <MarkerMenu marker={m} />
          </DropdownMenu>
        );
      })}
    </div>
  );
}
