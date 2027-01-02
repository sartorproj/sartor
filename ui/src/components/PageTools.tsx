import { Search } from 'lucide-react';
import { searchKeys, useOpenSearch } from '@/lib/searchContext';
import { useSelectedClusters, useServer } from '@/lib/server';
import { ClusterNotes } from './ClusterNotes';
import { ClusterSwitch } from './ClusterSwitch';
import { Pill } from './ops';
import { Button } from './ui/button';

/** `switch` when the page follows the cluster switch, `own` when it only has the cluster Sartor runs in. */
export type PageClusters = 'switch' | 'own';

/** For pages that only know the cluster Sartor runs in. */
function OwnCluster() {
  const { info, showClusters } = useServer();
  if (!info || !showClusters) return null;
  return (
    <Pill title={`This page only shows ${info.cluster}, the cluster Sartor runs in`} className="max-w-[16rem]">
      <span className="truncate">Only {info.cluster}</span>
    </Pill>
  );
}

function SearchButton() {
  const open = useOpenSearch();
  if (!open) return null;
  return (
    <Button variant="outline" size="sm" className="text-muted-foreground max-sm:w-8 max-sm:px-0" onClick={open} aria-haspopup="dialog">
      <Search aria-hidden />
      <span className="max-sm:sr-only">Search</span>
      <kbd className="font-sans text-xs max-sm:hidden">{searchKeys()}</kbd>
    </Button>
  );
}

/** What every page has at its top right. */
export function PageTools({ clusters }: { clusters?: PageClusters }) {
  return (
    <>
      {clusters === 'switch' && (
        <div className="lg:hidden">
          <ClusterSwitch compact />
        </div>
      )}
      {clusters === 'own' && <OwnCluster />}
      <SearchButton />
    </>
  );
}

/** What makes the numbers of the picked clusters incomplete. */
export function SwitchedNotes() {
  const [selected] = useSelectedClusters();
  return <ClusterNotes clusters={selected} />;
}
