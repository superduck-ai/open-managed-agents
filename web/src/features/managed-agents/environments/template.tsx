import { useI18n } from '../../../shared/i18n';
import { Textarea } from '../../../shared/ui/textarea';
import { Field, FieldError } from '../../../shared/ui/field';
import { EnvironmentSection, type EnvironmentFieldsProps } from './fields';
import { EnvironmentKeyValueRows } from './key-value-rows';

export { EnvironmentResources } from './resources';

export function EnvironmentInitScript({ values, onChange, errors, readOnly }: EnvironmentFieldsProps) {
  const { msg } = useI18n();
  return (
    <EnvironmentSection
      title={msg('environmentTemplate.initScript.title', 'Init script')}
      description={msg(
        'environmentTemplate.initScript.description',
        'Runs after packages are installed when the environment is built.',
      )}
    >
      <Field>
        <Textarea
          aria-label={msg('environmentTemplate.initScript.title', 'Init script')}
          className="min-h-32 font-mono text-xs [font-variant-ligatures:none] read-only:bg-muted/50"
          readOnly={readOnly}
          placeholder="curl -fsSL https://example.com/install.sh | bash"
          value={values.initScript}
          aria-invalid={Boolean(errors.initScript)}
          onChange={(event) => onChange({ ...values, initScript: event.target.value })}
        />
        {errors.initScript ? <FieldError>{errors.initScript}</FieldError> : null}
      </Field>
    </EnvironmentSection>
  );
}

export function EnvironmentVariables({ values, onChange, errors, readOnly }: EnvironmentFieldsProps) {
  const { msg } = useI18n();
  return (
    <EnvironmentSection
      title={msg('environmentTemplate.variables.title', 'Environment variables')}
      description={msg('environmentTemplate.variables.description', 'Set in every new sandbox.')}
    >
      <div className="space-y-3">
        <EnvironmentKeyValueRows
          rows={values.environmentRows}
          onRowsChange={(environmentRows) => onChange({ ...values, environmentRows })}
          errors={errors.environmentRows ?? {}}
          readOnly={readOnly}
          limit={64}
          labels={{
            key: (number) => msg('environmentTemplate.variables.key', 'Variable name {number}', { number }),
            value: (number) => msg('environmentTemplate.variables.value', 'Variable value {number}', { number }),
            remove: (key) => msg('environmentPage.removeMetadata', 'Remove {key}', { key }),
            add: msg('environmentTemplate.variables.add', 'Add variable'),
            empty: msg('environmentTemplate.variables.empty', 'No environment variables.'),
          }}
        />
      </div>
    </EnvironmentSection>
  );
}
