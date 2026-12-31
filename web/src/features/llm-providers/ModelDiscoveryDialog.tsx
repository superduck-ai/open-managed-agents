import { useId, useState } from 'react';
import { useI18n } from '../../shared/i18n';
import { Badge } from '../../shared/ui/badge';
import { Button } from '../../shared/ui/button';
import { Checkbox } from '../../shared/ui/checkbox';
import { Input } from '../../shared/ui/input';

export function ModelDiscoveryDialog({
  models,
  existingIds,
  fillCount,
  remainingQuota,
  onClose,
  onAccept,
}: {
  models: string[];
  fillCount: number;
  existingIds: ReadonlySet<string>;
  remainingQuota: number;
  onClose: () => void;
  onAccept: (ids: string[]) => void;
}) {
  const { msg } = useI18n();
  const titleId = useId();
  const [query, setQuery] = useState('');
  const [selected, setSelected] = useState<Set<string>>(
    () => new Set(models.filter((id) => !existingIds.has(id)).slice(0, remainingQuota)),
  );
  const visible = models.filter((id) => id.toLowerCase().includes(query.trim().toLowerCase()));
  const visibleAddable = visible.filter((id) => !existingIds.has(id));

  const selectVisible = () => {
    setSelected((current) => {
      const next = new Set(current);
      for (const id of visibleAddable) {
        if (next.size >= remainingQuota) break;
        next.add(id);
      }
      return next;
    });
  };

  const clearVisible = () => {
    setSelected((current) => {
      const next = new Set(current);
      for (const id of visibleAddable) next.delete(id);
      return next;
    });
  };

  return (
    <section
      aria-labelledby={titleId}
      className="grid min-h-0 gap-3 rounded-xl border-[0.5px] border-border bg-muted/30 p-3.5"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 id={titleId} className="text-sm font-medium">
          {msg('llmModels.chooseModels', 'Select models')}
        </h3>
        <span className="text-xs text-muted-foreground tabular-nums">
          {msg('llmModels.remainingQuota', '{count} slots remaining (max 100)', {
            count: String(remainingQuota),
          })}
        </span>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Input
          autoFocus
          className="min-w-40 flex-1 bg-background"
          aria-label={msg('llmModels.searchPlaceholder', 'Search models')}
          placeholder={msg('llmModels.searchPlaceholder', 'Search models')}
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={visibleAddable.length === 0 || selected.size >= remainingQuota}
          onClick={selectVisible}
        >
          {msg('llmModels.selectVisible', 'Select visible')}
        </Button>
        <Button type="button" variant="ghost" size="sm" disabled={visibleAddable.length === 0} onClick={clearVisible}>
          {msg('llmModels.clearVisible', 'Clear visible')}
        </Button>
      </div>
      <div className="subtle-scrollbar-auto max-h-72 divide-y-[0.5px] divide-border overflow-y-auto rounded-lg border-[0.5px] border-border bg-background">
        {visible.map((id) => {
          const exists = existingIds.has(id);
          const checked = exists || selected.has(id);
          const disabled = exists || (!checked && selected.size >= remainingQuota);
          return (
            <label
              key={id}
              className="flex min-w-0 items-center justify-between gap-3 px-3 py-2 text-sm hover:bg-accent/50"
            >
              <span className="flex min-w-0 items-center gap-2.5">
                <Checkbox
                  checked={checked}
                  disabled={disabled}
                  onCheckedChange={(value) =>
                    setSelected((current) => {
                      const next = new Set(current);
                      if (value && next.size < remainingQuota) next.add(id);
                      else next.delete(id);
                      return next;
                    })
                  }
                />
                <span className="break-all font-mono text-xs">{id}</span>
              </span>
              {exists ? (
                <Badge variant="secondary" className="shrink-0 text-[11px] font-normal">
                  {msg('llmModels.alreadyConfigured', 'Configured')}
                </Badge>
              ) : null}
            </label>
          );
        })}
        {!visible.length ? (
          <p className="px-3 py-4 text-sm text-muted-foreground">{msg('select.empty', 'No matching options.')}</p>
        ) : null}
      </div>
      {fillCount > 0 && (
        <p className="text-xs text-muted-foreground">
          {msg(
            'llmModels.fillHint',
            'Fill missing parameters for {count} configured models. Existing values will be kept.',
            { count: String(fillCount) },
          )}
        </p>
      )}
      <div className="flex flex-wrap items-center justify-end gap-2">
        <Button type="button" variant="outline" size="sm" onClick={onClose}>
          {msg('common.cancel', 'Cancel')}
        </Button>
        <Button
          type="button"
          size="sm"
          disabled={!selected.size && !fillCount}
          onClick={() => onAccept(models.filter((id) => selected.has(id)))}
        >
          {!selected.size && fillCount
            ? msg('llmModels.fillMissing', 'Fill missing parameters')
            : msg('llmModels.addSelected', 'Add selected models')}
        </Button>
      </div>
    </section>
  );
}
