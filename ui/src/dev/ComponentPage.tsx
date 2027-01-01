import { useState, type ReactNode } from 'react';
import { MemoryRouter } from 'react-router';
import { BellOff, GitPullRequest, Plus, X } from 'lucide-react';
import { FilterBar } from '@/components/FilterBar';
import { Pill } from '@/components/ops';
import { Facts, Page, PageTabs, Panel, ValueChange } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { EventList, Timeline, type TimelineChart } from '@/components/Timeline';
import { Button } from '@/components/ui/button';
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Tooltip } from '@/components/ui/tooltip';
import type { TimelineRow } from '@/lib/timeline';

const MINUTE = 60_000;
const TO = Date.parse('2026-12-30T14:00:00Z');
const FROM = TO - 300 * MINUTE;
const at = (minute: number) => FROM + minute * MINUTE;

const ROWS: TimelineRow[] = [
  { id: 'alerts', label: 'Alerts', events: [{ id: 'a1', time: at(282), label: 'Firing', tone: 'bad', detail: 'Memory was at the limit for 5 minutes.', to: '/alerts/1' }] },
  { id: 'sartor', label: 'Sartor', events: [{ id: 's1', time: at(271), label: 'Limit lowered, #512', tone: 'info', detail: 'Memory limit from 1.6 GiB to 1.2 GiB.', href: 'https://github.com/example/deployments/pull/512' }] },
  { id: 'deploys', label: 'Deployments', events: [{ id: 'd1', time: at(185), label: 'Version 2.15.0', tone: 'info' }], gaps: [{ from: at(20), to: at(115), reason: 'The agent was not running.' }] },
  { id: 'scaling', label: 'Scaling', events: [{ id: 'c1', time: at(125), label: '4 to 6 pods' }, { id: 'c2', time: at(170), label: '6 to 8 pods' }, { id: 'c3', time: at(205), label: '8 to 6 pods' }] },
  { id: 'pods', label: 'Pods', events: [283, 285, 288].map((m) => ({ id: `p${m}`, time: at(m), label: 'Out of memory', tone: 'warn' as const })) },
  { id: 'mesh', label: 'Traffic', events: [], state: 'No service mesh is connected' },
];

const CHART: TimelineChart = {
  label: 'Memory of the busiest pod',
  points: Array.from({ length: 61 }, (_, i) => ({ time: at(i * 5), value: i > 22 && i < 28 ? null : +(0.9 + 0.1 * Math.sin(i / 6) + (i > 40 ? (i - 40) * 0.012 : 0)).toFixed(3) })),
  limit: [
    { time: at(0), value: 1.6 },
    { time: at(271), value: 1.2 },
  ],
  request: [{ time: at(0), value: 1 }],
  format: (value) => `${value} GiB`,
};

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section aria-label={title} className="grid grid-cols-[minmax(0,1fr)] gap-3">
      <h2 className="mt-4 text-base font-semibold">{title}</h2>
      {children}
    </section>
  );
}

const Grid = ({ children }: { children: ReactNode }) => <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">{children}</div>;

function Components() {
  const [search, setSearch] = useState('');
  return (
    <main className="mx-auto max-w-6xl">
      <Page
        title="Components"
        sentence="What pages are made of. This page is only in development builds."
        crumbs={[{ label: 'Development', to: '/' }]}
        actions={
          <>
            <Button variant="outline">
              <BellOff aria-hidden />
              Mute for 1 h
            </Button>
            <Button>
              <GitPullRequest aria-hidden />
              Open pull request
            </Button>
          </>
        }
        tabs={<PageTabs label="Workload" tabs={[{ to: '/dev/components', label: 'Timeline', end: true }, { to: '/dev/components/sizing', label: 'Sizing', count: 2 }, { to: '/dev/components/usage', label: 'Usage' }, { to: '/dev/components/settings', label: 'Settings' }]} />}
      >
        <Section title="Timeline and events">
          <Panel title="What happened" note="Today, 09:00 to 14:00" flush>
            <Timeline label="Timeline of checkout-api" from={FROM} to={TO} rows={ROWS} chart={CHART} focus={{ time: at(282), label: 'The alert fired' }} />
          </Panel>
          <Panel title="All events" flush>
            <EventList from={FROM} to={TO} rows={ROWS} />
          </Panel>
        </Section>

        <Section title="Facts and values">
          <Panel>
            <Facts facts={[{ label: 'Memory', value: '1.2 GiB', note: 'too low' }, { label: 'CPU', value: '400m', note: 'fits' }, { label: 'Pods', value: '6' }, { label: 'Namespace', value: 'shop' }]} />
          </Panel>
          <Grid>
            <Panel title="As rows" flush>
              <Facts layout="rows" facts={[{ label: 'Cluster', value: 'prod-east' }, { label: 'Deployed by', value: 'Argo CD' }, { label: 'Memory limit', value: <ValueChange from="1.2 GiB" to="1.7 GiB" /> }]} />
            </Panel>
          </Grid>
        </Section>

        <Section title="Tags">
          <div className="flex flex-wrap gap-2">
            <Pill tone="bad"><X aria-hidden />Refused</Pill>
            <Pill tone="warn">Waiting</Pill>
            <Pill tone="good">Connected</Pill>
            <Pill tone="info">Open</Pill>
            <Pill>Not set up</Pill>
            <Pill tone="hpa">HPA</Pill>
            <Pill tone="keda">KEDA</Pill>
            <Pill tone="vpa">VPA</Pill>
          </div>
        </Section>

        <Section title="Controls">
          <div className="flex flex-wrap items-center gap-2">
            <Button>Main action</Button>
            <Button variant="outline">Other action</Button>
            <Button variant="ghost">Quiet action</Button>
            <Button variant="destructive">Delete</Button>
            <Button disabled>Not possible now</Button>
            <Tooltip text="Adds a cluster to this server">
              <Button variant="outline" size="icon" aria-label="Add a cluster">
                <Plus aria-hidden />
              </Button>
            </Tooltip>
            <Dialog>
              <DialogTrigger asChild>
                <Button variant="outline">Open a dialog</Button>
              </DialogTrigger>
              <DialogContent>
                <DialogTitle>Mute this alert for 1 hour?</DialogTitle>
                <DialogDescription>Nobody gets a message about it until 15:00. It stays in the list.</DialogDescription>
                <DialogFooter>
                  <DialogClose asChild>
                    <Button variant="outline">Cancel</Button>
                  </DialogClose>
                  <DialogClose asChild>
                    <Button>Mute</Button>
                  </DialogClose>
                </DialogFooter>
              </DialogContent>
            </Dialog>
          </div>
          <FilterBar
            result="12 of 51 workloads"
            moreActive={1}
            onClear={() => setSearch('')}
            more={
              <label className="grid gap-1.5">
                Autoscaler
                <Input placeholder="HPA, KEDA or VPA" />
              </label>
            }
          >
            <Input aria-label="Search" placeholder="Search" value={search} onChange={(e) => setSearch(e.target.value)} className="w-52" />
            <Select defaultValue="all">
              <SelectTrigger aria-label="Namespace" className="w-44">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">All namespaces</SelectItem>
                <SelectItem value="shop">shop</SelectItem>
              </SelectContent>
            </Select>
          </FilterBar>
        </Section>

        <Section title="States">
          <Grid>
            <Panel title="Loading" flush><Loading what="the changes" delay={0} /></Panel>
            <Panel title="Nothing yet" flush>
              <State kind="empty" title="No changes yet" action={<Button variant="outline">Choose workloads</Button>}>Sartor opens the first pull request when a workload has 24 hours of data.</State>
            </Panel>
            <Panel title="Nothing matches" flush>
              <State kind="noMatch" title="No workload matches" action={<Button variant="outline">Clear filters</Button>}>51 workloads are hidden by 2 filters.</State>
            </Panel>
            <Panel title="Partly missing" flush><State kind="partial" title="Without prod-west">Its agent is away since 09:12. The totals have its last values.</State></Panel>
            <Panel title="No right" flush><State kind="forbidden" title="Only admins change policies">You are a viewer. The admins of this server can give you the role.</State></Panel>
            <Panel title="Server away" flush>
              <State kind="away" title="The server doesn't answer" action={<Button variant="outline">Try again</Button>}>What you see is from 13:52. Trying again in 30 seconds.</State>
            </Panel>
            <Panel title="Off" flush><State kind="off" title="No service mesh is connected">With one, the timeline shows traffic and errors.</State></Panel>
            <Panel title="Not recorded" flush><State kind="notRecorded" title="Not recorded from 09:20 to 10:55">The agent was not running, so nobody knows what happened.</State></Panel>
            <Panel title="Needs a newer version" flush><State kind="outdated" title="Needs agent 0.6">This cluster has 0.5. All else works.</State></Panel>
          </Grid>
        </Section>
      </Page>
    </main>
  );
}

/** Every shared component in its states, for people and for the visual tests. */
export default function ComponentPage() {
  return (
    <MemoryRouter initialEntries={['/dev/components']}>
      <div className="min-h-screen bg-background text-foreground">
        <Components />
      </div>
    </MemoryRouter>
  );
}
