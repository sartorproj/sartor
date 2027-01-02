import { Check, ChevronsUpDown } from 'lucide-react';
import { Link } from 'react-router';
import { Button } from '@/components/ui/button';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { Tooltip } from '@/components/ui/tooltip';
import { SartorMark } from '@/components/SartorMark';
import { formatCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { cn } from '@/lib/utils';

const FOCUS = 'focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring';

/** Home when there is only one cluster and nothing to switch. */
function SartorHome({ collapsed, compact }: { collapsed: boolean; compact: boolean }) {
  const [selected] = useSelectedClusters();
  const mark = (size: 'sm' | 'md' | 'lg') => (
    <span
      className={cn(
        'grid shrink-0 place-items-center rounded-md bg-foreground text-background',
        size === 'lg' ? 'size-8' : 'size-6',
      )}
    >
      <SartorMark className={size === 'lg' ? 'size-4' : 'size-3.5'} />
    </span>
  );
  if (collapsed) {
    return (
      <Tooltip text="Sartor" side="right">
        <Link to={withClusters('/', selected)} className={cn('mx-auto flex size-9 items-center justify-center', FOCUS)} aria-label="Sartor home">
          {mark('lg')}
        </Link>
      </Tooltip>
    );
  }
  if (compact) {
    return (
      <Link to={withClusters('/', selected)} className={cn('flex max-w-40 items-center gap-1.5 text-xs font-semibold', FOCUS)} aria-label="Sartor home">
        {mark('sm')}
        <span className="truncate">Sartor</span>
      </Link>
    );
  }
  return (
    <Link
      to={withClusters('/', selected)}
      className={cn('flex h-9 w-full max-w-full items-center gap-1.5 rounded-md text-xs font-semibold', FOCUS)}
      aria-label="Sartor home"
    >
      {mark('sm')}
      <span className="min-w-0 truncate">Sartor</span>
    </Link>
  );
}

/** Picks one cluster or all; with a single one, shows Sartor as home instead. The choice is in the URL. */
export function ClusterSwitch({ collapsed = false, compact = false }: { collapsed?: boolean; /** In the header of phones and tablets. */ compact?: boolean }) {
  const { clusters, showClusters } = useServer();
  const [selected, select] = useSelectedClusters();
  if (clusters.length === 0) return null;
  if (!showClusters && selected.length === 0) return <SartorHome collapsed={collapsed} compact={compact} />;

  const all = `All clusters (${formatCount(clusters.length)})`;
  const text = selected.length === 0 ? all : selected.length === 1 ? selected[0] : `${formatCount(selected.length)} clusters`;
  const names = [...new Set([...clusters.map((c) => c.name), ...selected])].sort((a, b) => a.localeCompare(b));
  const item = (key: string, label: string, checked: boolean, onSelect: () => void) => (
    <DropdownMenuItem key={key} onSelect={onSelect} aria-current={checked || undefined} title={label} className="max-w-[24rem] gap-2 text-xs">
      <Check className={checked ? 'h-3.5 w-3.5 shrink-0' : 'invisible h-3.5 w-3.5 shrink-0'} />
      <span className="truncate">{label}</span>
    </DropdownMenuItem>
  );

  const trigger = (
    <DropdownMenuTrigger asChild>
      {collapsed ? (
        <Button
          variant="ghost"
          size="icon"
          className="mx-auto size-9 shrink-0 p-0"
          aria-label={`Cluster: ${text}`}
          title={text}
        >
          <span className="grid size-8 place-items-center rounded-md bg-foreground text-background">
            <SartorMark className="size-4" />
          </span>
        </Button>
      ) : compact ? (
        <Button variant="ghost" size="sm" className="max-w-40 gap-1.5 text-xs" aria-label={`Cluster: ${text}`} title={text}>
          <span className="truncate">{text}</span>
          <ChevronsUpDown className="h-3.5 w-3.5 shrink-0 opacity-50" />
        </Button>
      ) : (
        <Button variant="outline" size="sm" className="h-9 w-full max-w-full justify-start gap-1.5 text-xs" aria-label={`Cluster: ${text}`} title={text}>
          <span className="grid size-6 shrink-0 place-items-center rounded-md bg-foreground text-background">
            <SartorMark className="size-3.5" />
          </span>
          <span className="min-w-0 truncate">{text}</span>
          <ChevronsUpDown className="ml-auto h-3.5 w-3.5 shrink-0 opacity-50" />
        </Button>
      )}
    </DropdownMenuTrigger>
  );

  return (
    <DropdownMenu>
      {collapsed ? (
        <Tooltip text={text} side="right">
          {trigger}
        </Tooltip>
      ) : (
        trigger
      )}
      <DropdownMenuContent align="start" className="max-h-80">
        {item('', all, selected.length === 0, () => select([]))}
        <DropdownMenuSeparator />
        {names.map((name) => item(`c:${name}`, name, selected.includes(name), () => select([name])))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}