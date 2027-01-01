import { Navigate, useParams } from 'react-router';
import { Page } from '@/components/Page';
import { Loading } from '@/components/State';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';

/** Leads from the old address of a Fit Profile to the one in the cluster Sartor runs in. */
export default function FitProfileRedirect() {
  const { namespace = '', name = '' } = useParams<{ namespace: string; name: string }>();
  const { info } = useServer();
  const [selected] = useSelectedClusters();
  if (!info) {
    return (
      <Page title={name} crumbs={[{ label: 'Fit Profiles', to: '/fitprofiles' }]}>
        <Loading what="the Fit Profile" />
      </Page>
    );
  }
  const path = `/clusters/${encodeURIComponent(info.cluster)}/namespaces/${encodeURIComponent(namespace)}/fit-profiles/${encodeURIComponent(name)}`;
  return <Navigate to={withClusters(path, selected)} replace />;
}
