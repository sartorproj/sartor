import { Link } from 'react-router';
import { CodeBlock } from '@/components/CopyButton';
import { StepPanel } from '@/components/Steps';
import { Button } from '@/components/ui/button';
import { nextStep, type StartStep } from './startSteps';

function Step({ step, number, now, main }: { step: StartStep; number: number; now: boolean; main: boolean }) {
  const { run, link } = step;
  return (
    <StepPanel number={number} title={step.title} state={step.state}>
      <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-3">
        <p className="min-w-0 max-w-[70ch] flex-1 basis-72 text-muted-foreground [overflow-wrap:anywhere]">{step.text}</p>
        {link && (
          <Button asChild variant={main && now && !run ? 'default' : 'outline'}>
            <Link to={link.to}>{link.label}</Link>
          </Button>
        )}
      </div>
      {run && (
        <details open={now} className="mt-2">
          <summary className="w-fit cursor-pointer select-none py-1 text-13 font-medium text-primary hover:underline">{run.label}</summary>
          <div className="mt-2 grid gap-2">
            {run.commands.map((command, i) => (
              <CodeBlock key={i} text={command} what={`${run.label}, command ${i + 1}`} />
            ))}
            {run.note && <p className="text-13 text-muted-foreground">{run.note}</p>}
          </div>
        </details>
      )}
    </StepPanel>
  );
}

/** `main` when the next step may have the main button of the page. */
export function StartSteps({ steps, main = true }: { steps: StartStep[]; main?: boolean }) {
  const next = nextStep(steps);
  return (
    <ol aria-label="Set up Sartor" className="grid gap-3">
      {steps.map((step, i) => (
        <li key={step.id}>
          <Step step={step} number={i + 1} now={step === next} main={main} />
        </li>
      ))}
    </ol>
  );
}
