import { Check, ChevronsUpDown } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { Tooltip } from '@/components/ui/tooltip';
import { SartorMark } from '@/components/SartorMark';
import { formatCount } from '@/lib/format';
import { useSelectedClusters, useServer } from '@/lib/server';

/** Picks one cluster or all; nothing to pick with a single one. The choice is in the URL. */
export function ClusterSwitch({ collapsed = false }: { collapsed?: boolean }) {
  const { clusters, showClusters } = useServer();
  const [selected, select] = useSelectedClusters();
  if (clusters.length === 0 || (!showClusters && selected.length === 0)) return null;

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