import { Check, ChevronDown, Server } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { formatCount } from '@/lib/format';
import { useSelectedClusters, useServer } from '@/lib/server';

/** Picks one cluster or all; nothing to pick with a single one. The choice is in the URL. */
export function ClusterSwitch() {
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
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="outline" size="sm" className="h-7 max-w-[16rem] gap-1.5 text-xs" aria-label={`Cluster: ${text}`} title={text}>
          <Server className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
          <span className="truncate">{text}</span>
          <ChevronDown className="h-3.5 w-3.5 shrink-0 opacity-50" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="max-h-80">
        {item('', all, selected.length === 0, () => select([]))}
        <DropdownMenuSeparator />
        {names.map((name) => item(`c:${name}`, name, selected.includes(name), () => select([name])))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
