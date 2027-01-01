import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'react-router';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Textarea } from '@/components/ui/textarea';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Loader2 } from 'lucide-react';
import { fitProfile as toFitProfile, strategy as toStrategy } from '@/lib/v2/adapters';
import { fitProfilesQuery, strategiesQuery } from '@/lib/v2/queries';
import { AtelierForm } from '@/components/generator/AtelierForm';
import { WriteBackFields } from '@/components/generator/WriteBackFields';
import { CodeBlock } from '@/components/CopyButton';
import { Page, Panel } from '@/components/Page';
import { atelierYaml, EMPTY_ATELIER } from '@/lib/atelierYaml';
import { EMPTY_WRITE_BACK, fitProfileYaml, tailoringErrors, tailoringYaml, type TailoringInput } from '@/lib/generatorYaml';
import { DEFAULT_MIN_CONFIDENCE } from '@/lib/profileRecommendation';

const TABS = ['tailoring', 'fitprofile', 'atelier'] as const;
type GeneratorTab = (typeof TABS)[number];

export default function YAMLGenerator() {
  const [params, setParams] = useSearchParams();
  const activeTab = TABS.find((t) => t === params.get('kind')) ?? 'tailoring';
  const setActiveTab = (kind: GeneratorTab) =>
    setParams(
      (now) => {
        now.set('kind', kind);
        return now;
      },
      { replace: true },
    );
  const [atelier, setAtelier] = useState(EMPTY_ATELIER);

  // Load strategies and FitProfiles
  const { data: strategyList, isLoading: strategiesLoading } = useQuery(strategiesQuery());
  const strategies = strategyList?.items.map(toStrategy);

  const { data: fitProfileList, isLoading: fitProfilesLoading } = useQuery(fitProfilesQuery());
  const fitProfiles = fitProfileList?.items.map(toFitProfile);

  // FitProfile form state
  const [fitProfileName, setFitProfileName] = useState('');
  const [fitProfileNamespace, setFitProfileNamespace] = useState('default');
  const [chosenStrategy, setFitProfileStrategy] = useState('');
  const fitProfileStrategy = chosenStrategy || strategies?.[0]?.name || '';

  const selectedStrategy = strategies?.find((s) => s.name === fitProfileStrategy);
  const [fitProfileDisplayName, setFitProfileDisplayName] = useState('');
  const [fitProfileDescription, setFitProfileDescription] = useState('');
  const [fitProfileParams, setFitProfileParams] = useState('{}');
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const [strategyParams, setStrategyParams] = useState<Record<string, any>>({});

  // Tailoring form state
  const [tailoringName, setTailoringName] = useState('');
  const [tailoringNamespace, setTailoringNamespace] = useState('default');
  const [tailoringTargetKind, setTailoringTargetKind] = useState('Deployment');
  const [tailoringTargetName, setTailoringTargetName] = useState('');
  const [tailoringFitProfileName, setTailoringFitProfileName] = useState('');
  const [tailoringFitProfileNamespace, setTailoringFitProfileNamespace] = useState('default');
  const [tailoringWriteBack, setTailoringWriteBack] = useState(EMPTY_WRITE_BACK);
  const [tailoringAnalysisWindow, setTailoringAnalysisWindow] = useState('168h');
  const [tailoringPaused, setTailoringPaused] = useState(false);
  const [tailoringProfileMode, setTailoringProfileMode] = useState('recommend');
  const [tailoringMinConfidence, setTailoringMinConfidence] = useState(String(DEFAULT_MIN_CONFIDENCE));

  // Reset parameters to the strategy's examples whenever a different strategy loads
  const [paramsStrategy, setParamsStrategy] = useState<string>();
  if (selectedStrategy && selectedStrategy.name !== paramsStrategy) {
    setParamsStrategy(selectedStrategy.name);
    if (selectedStrategy.exampleParameters) {
      setFitProfileParams(JSON.stringify(selectedStrategy.exampleParameters, null, 2));
      setStrategyParams(selectedStrategy.exampleParameters);
    }
  }

  const tailoring: TailoringInput = {
    name: tailoringName,
    namespace: tailoringNamespace,
    targetKind: tailoringTargetKind,
    targetName: tailoringTargetName,
    fitProfileName: tailoringFitProfileName,
    fitProfileNamespace: tailoringFitProfileNamespace,
    profileMode: tailoringProfileMode,
    minConfidence: tailoringMinConfidence,
    ...tailoringWriteBack,
    analysisWindow: tailoringAnalysisWindow,
    paused: tailoringPaused,
  };
  const tailoringProblems = tailoringErrors(tailoring);

  const getGeneratedYAML = () => {
    if (activeTab === 'atelier') return atelierYaml(atelier);
    if (activeTab === 'tailoring') return tailoringYaml(tailoring);
    return fitProfileYaml({
      name: fitProfileName,
      namespace: fitProfileNamespace,
      strategy: fitProfileStrategy,
      displayName: fitProfileDisplayName,
      description: fitProfileDescription,
      parameters: fitProfileParams,
    });
  };

  const yaml = getGeneratedYAML();
  const ready = !yaml.startsWith('#');

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const renderStrategyParamInput = (key: string, schema: any, value: any, onChange: (value: any) => void) => {
    const paramType = schema?.type || (typeof value === 'number' ? 'number' : typeof value === 'boolean' ? 'boolean' : 'string');
    const description = schema?.description || '';
    const defaultValue = schema?.default !== undefined ? schema.default : value;

    if (paramType === 'boolean') {
      return (
        <div key={key} className="space-y-2">
          <Label htmlFor={`param-${key}`}>{key}</Label>
          <div className="flex items-center space-x-2">
            <input
              type="checkbox"
              id={`param-${key}`}
              checked={value === true}
              onChange={(e) => onChange(e.target.checked)}
              className="h-4 w-4 rounded border-input accent-primary"
            />
            <Label htmlFor={`param-${key}`} className="cursor-pointer text-sm text-muted-foreground">
              {description || key}
            </Label>
          </div>
        </div>
      );
    }

    if (paramType === 'number' || paramType === 'integer') {
      return (
        <div key={key} className="space-y-2">
          <Label htmlFor={`param-${key}`}>{key}</Label>
          <Input
            id={`param-${key}`}
            type="number"
            value={value ?? defaultValue ?? ''}
            onChange={(e) => onChange(paramType === 'integer' ? parseInt(e.target.value) || 0 : parseFloat(e.target.value) || 0)}
            placeholder={String(defaultValue || '')}
          />
          {description && <p className="text-xs text-muted-foreground">{description}</p>}
        </div>
      );
    }

    // String or enum
    if (schema?.enum) {
      return (
        <div key={key} className="space-y-2">
          <Label htmlFor={`param-${key}`}>{key}</Label>
          <Select
            value={value ?? defaultValue ?? ''}
            onValueChange={onChange}
          >
            <SelectTrigger id={`param-${key}`}>
              <SelectValue placeholder={`Select ${key}`} />
            </SelectTrigger>
            <SelectContent>
              {schema.enum.map((opt: string) => (
                <SelectItem key={opt} value={opt}>{opt}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          {description && <p className="text-xs text-muted-foreground">{description}</p>}
        </div>
      );
    }

    return (
      <div key={key} className="space-y-2">
        <Label htmlFor={`param-${key}`}>{key}</Label>
        <Input
          id={`param-${key}`}
          type="text"
          value={value ?? defaultValue ?? ''}
          onChange={(e) => onChange(e.target.value)}
          placeholder={String(defaultValue || '')}
        />
        {description && <p className="text-xs text-muted-foreground">{description}</p>}
      </div>
    );
  };

  return (
    <Page title="YAML generator" clusters="own" sentence="Writes the resources of Sartor for you. Nothing is sent to a cluster.">
      <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(0,1fr)]">
      <Tabs value={activeTab} onValueChange={(v) => setActiveTab(v as GeneratorTab)} className="min-w-0">
        <TabsList>
          <TabsTrigger value="tailoring">Tailoring</TabsTrigger>
          <TabsTrigger value="fitprofile">Fit Profile</TabsTrigger>
          <TabsTrigger value="atelier">Atelier</TabsTrigger>
        </TabsList>

        <TabsContent value="fitprofile" className="space-y-4">
          <Panel title="Fit Profile" note="How usage becomes requests">
            <div className="space-y-4">
              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label htmlFor="fp-name">Name *</Label>
                  <Input
                    id="fp-name"
                    value={fitProfileName}
                    onChange={(e) => setFitProfileName(e.target.value)}
                    placeholder="my-fitprofile"
                  />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="fp-namespace">Namespace *</Label>
                  <Input
                    id="fp-namespace"
                    value={fitProfileNamespace}
                    onChange={(e) => setFitProfileNamespace(e.target.value)}
                    placeholder="default"
                  />
                </div>
              </div>

              <div className="space-y-2">
                <Label htmlFor="fp-strategy">Strategy *</Label>
                {strategiesLoading ? (
                  <div className="flex items-center gap-2">
                    <Loader2 className="w-4 h-4 animate-spin" />
                    <span className="text-sm text-muted-foreground">Loading strategies...</span>
                  </div>
                ) : (
                  <Select
                    value={fitProfileStrategy}
                    onValueChange={(value) => {
                      setFitProfileStrategy(value);
                      const strategy = strategies?.find(s => s.name === value);
                      if (strategy?.exampleParameters) {
                        setFitProfileParams(JSON.stringify(strategy.exampleParameters, null, 2));
                        setStrategyParams(strategy.exampleParameters);
                      }
                    }}
                  >
                    <SelectTrigger id="fp-strategy">
                      <SelectValue placeholder="Select a strategy" />
                    </SelectTrigger>
                    <SelectContent>
                      {!strategies || strategies.length === 0 ? (
                        <SelectItem value="" disabled>No strategies available</SelectItem>
                      ) : (
                        strategies.map((s) => (
                          <SelectItem key={s.name} value={s.name}>
                            {s.displayName || s.name}
                          </SelectItem>
                        ))
                      )}
                    </SelectContent>
                  </Select>
                )}
                {selectedStrategy && (
                  <p className="text-xs text-muted-foreground mt-1">
                    {selectedStrategy.description}
                  </p>
                )}
              </div>

              <div className="space-y-2">
                <Label htmlFor="fp-display-name">Display Name</Label>
                <Input
                  id="fp-display-name"
                  value={fitProfileDisplayName}
                  onChange={(e) => setFitProfileDisplayName(e.target.value)}
                  placeholder={selectedStrategy?.displayName || "Balanced Profile"}
                />
              </div>

              <div className="space-y-2">
                <Label htmlFor="fp-description">Description</Label>
                <Textarea
                  id="fp-description"
                  value={fitProfileDescription}
                  onChange={(e) => setFitProfileDescription(e.target.value)}
                  placeholder={selectedStrategy?.description || "A balanced optimization profile"}
                  rows={3}
                />
              </div>

              {/* Strategy-specific parameters */}
              {selectedStrategy && selectedStrategy.parametersSchema && (
                <div className="space-y-4 border-t border-border pt-4">
                  <div>
                    <Label>Strategy Parameters</Label>
                    <p className="text-xs text-muted-foreground mb-4">
                      Configure parameters specific to the {selectedStrategy.displayName} strategy
                    </p>
                  </div>
                  <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
                    {/* eslint-disable-next-line @typescript-eslint/no-explicit-any */}
                    {selectedStrategy.parametersSchema?.properties && Object.entries(selectedStrategy.parametersSchema.properties as Record<string, any>).map(([key, schema]: [string, any]) => {
                      const currentValue = strategyParams[key] ?? schema.default;
                      return renderStrategyParamInput(
                        key,
                        schema,
                        currentValue,
                        (newValue) => {
                          const updated = { ...strategyParams, [key]: newValue };
                          setStrategyParams(updated);
                          setFitProfileParams(JSON.stringify(updated, null, 2));
                        }
                      );
                    })}
                  </div>
                </div>
              )}
            </div>
          </Panel>
        </TabsContent>

        <TabsContent value="tailoring" className="space-y-4">
          <Panel title="Tailoring" note="Which workload Sartor follows, and where its values are in Git">
            <div className="space-y-4">
              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label htmlFor="t-name">Name *</Label>
                  <Input
                    id="t-name"
                    value={tailoringName}
                    onChange={(e) => setTailoringName(e.target.value)}
                    placeholder="my-tailoring"
                  />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="t-namespace">Namespace *</Label>
                  <Input
                    id="t-namespace"
                    value={tailoringNamespace}
                    onChange={(e) => setTailoringNamespace(e.target.value)}
                    placeholder="default"
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label htmlFor="t-target-kind">Target Kind *</Label>
                  <Select
                    value={tailoringTargetKind}
                    onValueChange={setTailoringTargetKind}
                  >
                    <SelectTrigger id="t-target-kind">
                      <SelectValue placeholder="Select target kind" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="Deployment">Deployment</SelectItem>
                      <SelectItem value="StatefulSet">StatefulSet</SelectItem>
                      <SelectItem value="DaemonSet">DaemonSet</SelectItem>
                    </SelectContent>
                  </Select>
                </div>
                <div className="space-y-2">
                  <Label htmlFor="t-target-name">Target Name *</Label>
                  <Input
                    id="t-target-name"
                    value={tailoringTargetName}
                    onChange={(e) => setTailoringTargetName(e.target.value)}
                    placeholder="my-app"
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label htmlFor="t-fitprofile-name">FitProfile Name *</Label>
                  {fitProfilesLoading ? (
                    <div className="flex items-center gap-2">
                      <Loader2 className="w-4 h-4 animate-spin" />
                      <span className="text-sm text-muted-foreground">Loading FitProfiles...</span>
                    </div>
                  ) : (
                    <Select
                      value={tailoringFitProfileName}
                      onValueChange={(value) => {
                        setTailoringFitProfileName(value);
                        const profile = fitProfiles?.find(p => p.metadata.name === value);
                        if (profile) {
                          setTailoringFitProfileNamespace(profile.metadata.namespace);
                        }
                      }}
                    >
                      <SelectTrigger id="t-fitprofile-name">
                        <SelectValue placeholder="Select a FitProfile" />
                      </SelectTrigger>
                      <SelectContent>
                        {fitProfiles?.map((p) => {
                          const fullName = `${p.metadata.namespace}/${p.metadata.name}`;
                          return (
                            <SelectItem key={fullName} value={p.metadata.name}>
                              {p.spec.displayName || p.metadata.name} ({p.metadata.namespace})
                            </SelectItem>
                          );
                        })}
                      </SelectContent>
                    </Select>
                  )}
                </div>
                <div className="space-y-2">
                  <Label htmlFor="t-fitprofile-namespace">FitProfile Namespace</Label>
                  <Input
                    id="t-fitprofile-namespace"
                    value={tailoringFitProfileNamespace}
                    onChange={(e) => setTailoringFitProfileNamespace(e.target.value)}
                    placeholder="default"
                    readOnly
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                  <Label htmlFor="t-profile-mode">Recommended Profile</Label>
                  <Select value={tailoringProfileMode} onValueChange={setTailoringProfileMode}>
                    <SelectTrigger id="t-profile-mode">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="recommend">Only show it</SelectItem>
                      <SelectItem value="auto">Use it automatically</SelectItem>
                    </SelectContent>
                  </Select>
                  <p className="text-xs text-muted-foreground">
                    {tailoringProfileMode === 'auto'
                      ? 'Sartor sizes with the settings that suit the usage pattern; the FitProfile above stays the fallback. Needs a Sartor version that recommends profiles.'
                      : 'The FitProfile above decides how the workload is sized'}
                  </p>
                </div>
                {tailoringProfileMode === 'auto' && (
                  <div className="space-y-2">
                    <Label htmlFor="t-min-confidence">Minimum Pattern Confidence (%)</Label>
                    <Input
                      id="t-min-confidence"
                      type="number"
                      min={0}
                      max={100}
                      value={tailoringMinConfidence}
                      onChange={(e) => setTailoringMinConfidence(e.target.value)}
                      placeholder={String(DEFAULT_MIN_CONFIDENCE)}
                      aria-invalid={tailoringProblems.minConfidence ? true : undefined}
                      aria-describedby={tailoringProblems.minConfidence ? 't-min-confidence-note' : undefined}
                    />
                    {tailoringProblems.minConfidence && (
                      <p id="t-min-confidence-note" className="text-xs text-bad">{tailoringProblems.minConfidence}</p>
                    )}
                  </div>
                )}
              </div>

              <WriteBackFields value={tailoringWriteBack} onChange={setTailoringWriteBack} errors={tailoringProblems} />

              <div className="space-y-2">
                <Label htmlFor="t-analysis-window">Analysis Window</Label>
                <Input
                  id="t-analysis-window"
                  value={tailoringAnalysisWindow}
                  onChange={(e) => setTailoringAnalysisWindow(e.target.value)}
                  placeholder="168h"
                  aria-invalid={tailoringProblems.analysisWindow ? true : undefined}
                  aria-describedby="t-analysis-window-note"
                />
                <p id="t-analysis-window-note" className={tailoringProblems.analysisWindow ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
                  {tailoringProblems.analysisWindow ?? 'Duration format: 30s, 5m, 1h, 24h, 168h (7 days). Leave empty for the default.'}
                </p>
              </div>

              <div className="flex items-center space-x-2">
                <input
                  type="checkbox"
                  id="t-paused"
                  checked={tailoringPaused}
                  onChange={(e) => setTailoringPaused(e.target.checked)}
                  className="h-4 w-4 rounded border-input accent-primary"
                />
                <Label htmlFor="t-paused" className="cursor-pointer">
                  Paused (dry-run mode)
                </Label>
              </div>
            </div>
          </Panel>
        </TabsContent>

        <TabsContent value="atelier" className="space-y-4">
          <AtelierForm value={atelier} onChange={setAtelier} />
        </TabsContent>
      </Tabs>

      <Panel title="Apply this" className="xl:sticky xl:top-4 xl:mt-11">
        {ready ? (
          <div className="grid gap-3">
            <CodeBlock text={yaml} what="the YAML" />
            <p className="text-13 text-muted-foreground">Save it to a file and run kubectl apply -f with it, or commit it where Argo CD or Flux reads.</p>
          </div>
        ) : (
          <p className="text-muted-foreground">The YAML shows up here when the fields with a star are filled in.</p>
        )}
      </Panel>
      </div>
    </Page>
  );
}
