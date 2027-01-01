import { Link } from 'react-router';
import { Pill } from '@/components/ops';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { alertPath, severityView, stateView, type Alert } from '@/lib/alerts';
import { pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';

function Place({ alert }: { alert: Alert }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const { workload, cluster } = alert;
  if (!workload) return <span className="text-muted-foreground">No workload found{cluster && showClusters && <>, in {cluster}</>}</span>;
  return (
    <>
      <Link to={withClusters(workloadPath(workload), selected)} className="font-medium hover:underline [overflow-wrap:anywhere]">
        {workload.name}
      </Link>
      <div className="text-13 text-muted-foreground [overflow-wrap:anywhere]">
        {workload.namespace}
        {showClusters && ` in ${workload.cluster}`}
      </div>
    </>
  );
}

export function AlertTable({ alerts, now, label }: { alerts: Alert[]; now: number; label: string }) {
  const [selected] = useSelectedClusters();
  return (
    <Table aria-label={label} className="table-fixed text-sm">
      <TableHeader>
        <TableRow>
          <TableHead>Alert</TableHead>
          <TableHead className="hidden w-[30%] md:table-cell">Workload</TableHead>
          <TableHead className="w-36 sm:w-56">Since</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {alerts.map((alert) => {
          const severity = severityView(alert.severity);
          const state = stateView(alert, now);
          return (
            <TableRow key={alert.id}>
              <TableCell className="align-top">
                <Link to={withClusters(alertPath(alert.id), selected)} className="line-clamp-2 font-medium text-primary hover:underline [overflow-wrap:anywhere] pointer-coarse:py-1" title={alert.title}>
                  {alert.title}
                </Link>
                <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-13 text-muted-foreground">
                  <Pill tone={severity.tone}>{severity.label}</Pill>
                  {alert.generation > 1 && <span>fired {pluralCount(alert.generation, 'time')}</span>}
                  {alert.signalCount > 1 && <span>{pluralCount(alert.signalCount, 'signal')}</span>}
                </div>
                <div className="mt-1 md:hidden">
                  <Place alert={alert} />
                </div>
              </TableCell>
              <TableCell className="hidden align-top md:table-cell">
                <Place alert={alert} />
              </TableCell>
              <TableCell className="align-top text-muted-foreground">
                <span className="block text-foreground">{state.text}</span>
                <time dateTime={alert.openedAt} className="text-13 tabular-nums">
                  {new Date(alert.openedAt).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })}
                </time>
              </TableCell>
            </TableRow>
          );
        })}
      </TableBody>
    </Table>
  );
}
