import { useState } from 'react';

import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '../../shared/ui/tabs';
import { lazyExport } from '../../shared/lib/lazy';
import { DatasetPanel } from './DatasetPanel';
import { RubricPanel } from './RubricPanel';
import { TaskPanel } from './TaskPanel';

const EvaluationCreateDialog = lazyExport(() => import('./EvaluationDialogs'), 'EvaluationCreateDialog', null);

type EvaluationTab = 'tasks' | 'datasets' | 'rubrics';

export function EvaluationsPage() {
  const { msg } = useI18n();
  const [tab, setTab] = useState<EvaluationTab>('tasks');
  const [creating, setCreating] = useState(false);
  const openCreate = () => setCreating(true);
  return (
    <section className="relative min-h-[calc(100vh-48px)] bg-background text-foreground">
      <header className="mb-4 flex flex-col gap-4 sm:flex-row sm:items-start sm:justify-between">
        <div>
          <h1 className="text-2xl leading-8 font-medium">{pageTitle(tab, msg)}</h1>
          <p className="mt-2 max-w-[720px] text-sm leading-5 text-muted-foreground">{pageDescription(tab, msg)}</p>
        </div>
        <Button type="button" onClick={openCreate}>
          {createLabel(tab, msg)}
        </Button>
      </header>
      <Tabs value={tab} onValueChange={(value) => setTab(evaluationTab(value))}>
        <TabsList variant="line" className="mb-4">
          <TabsTrigger value="tasks">{msg('evaluations.tasks', 'Tasks')}</TabsTrigger>
          <TabsTrigger value="datasets">{msg('evaluations.datasets', 'Datasets')}</TabsTrigger>
          <TabsTrigger value="rubrics">{msg('evaluations.rubrics', 'Rubrics')}</TabsTrigger>
        </TabsList>
        <TabsContent value="tasks">
          <TaskPanel onCreate={openCreate} />
        </TabsContent>
        <TabsContent value="datasets">
          <DatasetPanel onCreate={openCreate} />
        </TabsContent>
        <TabsContent value="rubrics">
          <RubricPanel onCreate={openCreate} />
        </TabsContent>
      </Tabs>
      {creating && (
        <EvaluationCreateDialog
          kind={tab === 'tasks' ? 'evaluate' : tab === 'datasets' ? 'dataset' : 'rubric'}
          open
          onOpenChange={setCreating}
        />
      )}
    </section>
  );
}

function evaluationTab(value: string): EvaluationTab {
  if (value === 'datasets' || value === 'rubrics') return value;
  return 'tasks';
}

function createLabel(tab: EvaluationTab, msg: (id: string, fallback: string) => string) {
  if (tab === 'datasets') return msg('evaluations.createDataset', 'Create dataset');
  if (tab === 'rubrics') return msg('evaluations.createRubric', 'Create rubric');
  return msg('evaluations.createTask', 'New task');
}

function pageTitle(tab: EvaluationTab, msg: (id: string, fallback: string) => string) {
  if (tab === 'datasets') return msg('evaluations.datasets', 'Datasets');
  if (tab === 'rubrics') return msg('evaluations.rubrics', 'Rubrics');
  return msg('evaluations.title', 'Evaluation');
}

function pageDescription(tab: EvaluationTab, msg: (id: string, fallback: string) => string) {
  if (tab === 'datasets') {
    return msg('evaluations.datasetDescription', 'Manage reusable cases for checking agent behavior.');
  }
  if (tab === 'rubrics') {
    return msg('evaluations.rubricDescription', 'Define scoring rules so results stay comparable.');
  }
  return msg('evaluations.description', 'Score an agent against a dataset and a rubric.');
}
