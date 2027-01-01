import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { ScrollText, Trash2 } from 'lucide-react';
import { Link, useNavigate, useParams } from 'react-router';
import { AccessGate } from '@/components/access/AccessGate';
import { AccessProblem, AccessRuleForm, OwnRule } from '@/components/access/AccessRuleForm';
import { useRulesChanged } from '@/components/access/useRulesChanged';
import { ApiProblem } from '@/components/ApiProblem';
import { InlineNote, Section } from '@/components/detail/primitives';
import { Page, Panel } from '@/components/Page';
import { Loading } from '@/components/State';
import { Button } from '@/components/ui/button';
import { ruleSentence, type AccessRule } from '@/lib/accessRules';
import { actorText } from '@/lib/changePhase';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isMissing, isOutdated } from '@/lib/v2/client';
import { accessRuleQuery } from '@/lib/v2/queries';

const LIST = { label: 'Access rules', to: '/access' };

export function NewAccessRule() {
  return (
    <Page title="New access rule" crumbs={[LIST]}>
      <AccessGate page="access">
        <AccessRuleForm />
      </AccessGate>
    </Page>
  );
}

/** Asks before the rule is deleted. */
function DeleteRule({ rule, onCancel }: { rule: AccessRule; onCancel: () => void }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const rulesChanged = useRulesChanged();
  const remove = useMutation({
    mutationFn: () => apiV2.deleteAccessRule(rule.name, rule),
    onSuccess: () => {
      rulesChanged();
      navigate('/access', { state: { deleted: rule.name } });
    },
  });
  const outdated = remove.error && isOutdated(remove.error);
  return (
    <Section id="delete-rule" title={`Delete ${rule.name}?`} description="It can't be brought back.">
      <div className="space-y-3">
        <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">This goes away, unless another rule{rule.subject.type === 'apiKey' && ' or the key itself'} gives it too: {ruleSentence(rule)}</p>
        {outdated ? (
          <p role="alert" className="text-13 text-bad">
            {isMissing(remove.error) ? 'Somebody else deleted it already.' : 'Somebody changed the rule after you opened it, so it was not deleted.'}
          </p>
        ) : (
          remove.error && <AccessProblem error={remove.error} doing="delete" />
        )}
        <div className="flex flex-wrap gap-2">
          {outdated ? (
            <Button
              variant="outline"
              onClick={() => {
                client.resetQueries({ queryKey: ['v2', 'access-rule', rule.name] });
                onCancel();
              }}
            >
              Show it as it is now
            </Button>
          ) : (
            <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate()}>
              {remove.isPending ? 'Deleting…' : 'Delete rule'}
            </Button>
          )}
          <Button variant="ghost" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </div>
    </Section>
  );
}

function Rule({ name }: { name: string }) {
  const { info } = useServer();
  // As for policies, the form starts from what is there now, and nothing takes it away after that.
  const { data: rule, error, refetch, isFetchedAfterMount } = useQuery({ ...accessRuleQuery(name), staleTime: 0, refetchOnReconnect: false });
  const [deleting, setDeleting] = useState(false);
  if (error) return <ApiProblem error={error} what="the access rule" missing={`There is no access rule ${name}`} onRetry={refetch} />;
  if (!rule || !isFetchedAfterMount) return <Panel flush><Loading what="the access rule" /></Panel>;
  const events = `/audit?${new URLSearchParams({ objectType: 'accessRule', object: rule.name })}`;
  return (
    <>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2 text-13 text-muted-foreground">
        <span className="min-w-0 [overflow-wrap:anywhere]" title={`Created by ${actorText(rule.createdBy)} on ${new Date(rule.createdAt).toLocaleString()}`}>
          changed by {actorText(rule.updatedBy)} on {new Date(rule.updatedAt).toLocaleString()}
        </span>
        <span className="flex flex-wrap gap-2 sm:ml-auto">
          <Button asChild variant="outline" size="sm">
            <Link to={events}>
              <ScrollText /> In the audit log
            </Link>
          </Button>
          {rule.source !== 'settings' && (
            <Button variant="outline" size="sm" disabled={deleting} onClick={() => setDeleting(true)}>
              <Trash2 /> Delete
            </Button>
          )}
        </span>
      </div>
      <OwnRule subject={rule.subject} caller={info?.caller} />
      {deleting && <DeleteRule rule={rule} onCancel={() => setDeleting(false)} />}
      {rule.source === 'settings' ? (
        <>
          <InlineNote>This rule comes from the settings of the server and can only be changed there.</InlineNote>
          <Section title="Access rule">
            <div className="space-y-2 text-13 [overflow-wrap:anywhere]">
              <p>{ruleSentence(rule)}</p>
              {rule.description && <p className="whitespace-pre-line text-muted-foreground">{rule.description}</p>}
            </div>
          </Section>
        </>
      ) : (
        <AccessRuleForm key={rule.name} rule={rule} />
      )}
    </>
  );
}

export function AccessRulePage() {
  const { rule: name = '' } = useParams();
  return (
    <Page title={name} crumbs={[LIST]}>
      <AccessGate page="access">
        <Rule key={name} name={name} />
      </AccessGate>
    </Page>
  );
}
