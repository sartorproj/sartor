import { Link } from 'react-router';
import { Page, Panel } from '@/components/Page';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';

export default function NotFound() {
  return (
    <Page title="Not found">
      <Panel flush>
        <State kind="empty" title="There is no such page" action={<Button asChild><Link to="/">Go to Home</Link></Button>}>
          The address may be wrong, or what was here is gone.
        </State>
      </Panel>
    </Page>
  );
}
