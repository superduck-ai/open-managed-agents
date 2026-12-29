import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { TelemetryDestinationsPage } from '../telemetry-destinations/TelemetryDestinationsPage';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Copy, Save, X } from 'lucide-react';
import { useEffect, useMemo, useRef, useState, type InputHTMLAttributes, type ReactElement } from 'react';
import { CostPage } from '../analytics/AnalyticsPages';
import { canManageMembers } from '../../shared/permissions/members';
import { MembersAccessDenied } from './MembersAccessDenied';
import { useAuth } from '../../shared/auth/context';
import { Alert, AlertDescription } from '../../shared/ui/alert';
import { Button } from '../../shared/ui/button';
import { ResourcePageHeader } from '../../shared/ui/resource-page-header';
import { useI18n } from '../../shared/i18n';
import { Field, FieldLabel } from '../../shared/ui/field';
import { Input } from '../../shared/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '../../shared/ui/select';
import { Skeleton } from '../../shared/ui/skeleton';
import { Switch } from '../../shared/ui/switch';
import {
  getOrganization,
  getOrganizationProfile,
  updateOrganization,
  updateOrganizationProfile,
  type Organization,
  type OrganizationPhysicalAddress,
  type OrganizationProfile,
  type UpdateOrganizationInput,
  type UpdateOrganizationProfileInput,
} from '../../shared/organization/api';
import { useWorkspace } from '../../shared/workspaces/context';
import { canManageOrganization } from '../../shared/permissions/organization';
import {
  AppearanceSettingsPage,
  ProfileSettingsPage,
  settingsSectionFromPath,
  type SettingsPageSection,
} from './feature-pages';
import { OrganizationMembersPage } from './OrganizationMembersPage';
import { buildWorkspaceFilterHref } from './workspace-members/memberWorkspaceFilter';
import { WorkspacesSettingsPage } from './WorkspacesSettingsPage';
import { RetiredConsolePage } from '../dashboard/RetiredConsolePage';
import { WorkspaceSettingsRedirect } from './WorkspaceSettingsRedirect';

type FormState = {
  name: string;
  line1: string;
  line2: string;
  country: string;
  state: string;
  city: string;
  postalCode: string;
};

const emptyForm: FormState = {
  name: '',
  line1: '',
  line2: '',
  country: '',
  state: '',
  city: '',
  postalCode: '',
};

export function OrganizationSettingsPage({
  section = 'organization',
}: {
  section?: SettingsPageSection;
}): ReactElement {
  const location = useLocation();
  const navigate = useNavigate();
  const resolvedSection = section === 'organization' ? settingsSectionFromPath(location.pathname) : section;

  if (resolvedSection === 'api-keys') {
    return <WorkspaceSettingsRedirect resource="keys" />;
  }

  return (
    <>
      {resolvedSection === 'profile' ? <ProfileSettingsPage /> : null}
      {resolvedSection === 'appearance' ? <AppearanceSettingsPage /> : null}
      {resolvedSection === 'organization' ? <OrganizationSettingsContent /> : null}
      {resolvedSection === 'members' ? (
        <OrganizationMembersPage
          routeSearch={location.searchStr}
          onWorkspaceFilterChange={(workspaceId) => {
            const href = buildWorkspaceFilterHref(location.pathname, location.searchStr, location.hash, workspaceId);
            if (href !== location.href) {
              void navigate({ href, replace: true });
            }
          }}
        />
      ) : null}
      {resolvedSection === 'workspaces' ? <WorkspacesSettingsPage /> : null}
      {resolvedSection === 'cost' ? <OrganizationCostSettings /> : null}
      {resolvedSection === 'telemetry' ? <TelemetryDestinationsPage /> : null}
      {resolvedSection === 'retired' ? <RetiredConsolePage organizationSettings /> : null}
    </>
  );
}

function OrganizationCostSettings() {
  const { account } = useAuth();
  const { msg } = useI18n();
  if (!canManageMembers(account)) {
    return (
      <MembersAccessDenied
        description={msg(
          'analytics.cost.accessDenied',
          'Only organization administrators can view cost across workspaces.',
        )}
      />
    );
  }
  return <CostPage />;
}

export function OrganizationSettingsContent() {
  const { msg } = useI18n();
  const { account, csrfToken, refresh } = useAuth();
  const { orgUuid } = useWorkspace();
  const queryClient = useQueryClient();
  const bootstrapOrganization = account?.memberships?.find((membership) => membership.organization?.uuid)?.organization;
  const activeOrgUuid = orgUuid ?? bootstrapOrganization?.uuid;
  const canManage = canManageOrganization(account, activeOrgUuid);
  const readOnly = !canManage;
  const initialForm = useMemo<FormState>(
    () => ({ ...emptyForm, name: bootstrapOrganization?.name ?? '' }),
    [bootstrapOrganization?.name],
  );

  const organizationQuery = useQuery({
    queryKey: ['console', 'organization', activeOrgUuid],
    queryFn: () => getOrganization(activeOrgUuid ?? ''),
    enabled: Boolean(activeOrgUuid),
    retry: false,
  });
  const profileQuery = useQuery({
    queryKey: ['console', 'organization-profile', activeOrgUuid],
    queryFn: () => getOrganizationProfile(activeOrgUuid ?? ''),
    enabled: Boolean(activeOrgUuid),
    retry: false,
  });

  const [form, setForm] = useState<FormState>(() => initialForm);
  const [savedForm, setSavedForm] = useState<FormState>(() => initialForm);
  const savedFormRef = useRef<FormState>(initialForm);
  const hydratedOrgRef = useRef<string | null>(null);
  const [allowApiKeys, setAllowApiKeys] = useState(true);
  const [savedAllowApiKeys, setSavedAllowApiKeys] = useState(true);
  const [copied, setCopied] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [switchError, setSwitchError] = useState<string | null>(null);

  useEffect(() => {
    savedFormRef.current = savedForm;
  }, [savedForm]);

  useEffect(() => {
    if (!organizationQuery.data || !profileQuery.data) {
      return;
    }
    const next = formFromOrganization(organizationQuery.data, profileQuery.data);
    const apiKeysEnabled = organizationAllowsApiKeys(organizationQuery.data);
    const shouldHydrateOrg = hydratedOrgRef.current !== (activeOrgUuid ?? null);
    setForm((current) =>
      shouldHydrateOrg || sameForm(normalizeForm(current), normalizeForm(savedFormRef.current)) ? next : current,
    );
    hydratedOrgRef.current = activeOrgUuid ?? null;
    savedFormRef.current = next;
    setSavedForm(next);
    setAllowApiKeys(apiKeysEnabled);
    setSavedAllowApiKeys(apiKeysEnabled);
    setFormError(null);
    setSwitchError(null);
  }, [activeOrgUuid, organizationQuery.data, profileQuery.data]);

  const updateOrganizationMutation = useMutation({
    mutationFn: (input: UpdateOrganizationInput) => updateOrganization(activeOrgUuid ?? '', input, csrfToken),
    onSuccess: async (organization) => {
      queryClient.setQueryData(['console', 'organization', activeOrgUuid], organization);
      await queryClient.invalidateQueries({ queryKey: ['auth', 'bootstrap'] });
      await refresh();
    },
  });

  const updateProfileMutation = useMutation({
    mutationFn: (input: UpdateOrganizationProfileInput) =>
      updateOrganizationProfile(activeOrgUuid ?? '', input, csrfToken),
    onSuccess: (profile) => {
      queryClient.setQueryData(['console', 'organization-profile', activeOrgUuid], profile);
    },
  });

  const normalizedForm = useMemo(() => normalizeForm(form), [form]);
  const normalizedSavedForm = useMemo(() => normalizeForm(savedForm), [savedForm]);
  const isDirty = !sameForm(normalizedForm, normalizedSavedForm);
  const addressValid = isAddressValid(normalizedForm);
  const isSaving = updateOrganizationMutation.isPending || updateProfileMutation.isPending;
  const canSave =
    canManage && Boolean(activeOrgUuid) && isDirty && addressValid && normalizedForm.name !== '' && !isSaving;
  const organizationId = organizationQuery.data?.uuid ?? activeOrgUuid ?? '';

  const copyOrganizationId = async () => {
    try {
      await navigator.clipboard?.writeText(organizationId);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1600);
    } catch {
      setCopied(false);
    }
  };

  const handleSave = async () => {
    if (!canSave) {
      return;
    }
    setFormError(null);
    try {
      if (normalizedForm.name !== normalizedSavedForm.name) {
        await updateOrganizationMutation.mutateAsync({ name: normalizedForm.name });
      }
      if (!sameAddressPayload(addressPayload(normalizedForm), addressPayload(normalizedSavedForm))) {
        await updateProfileMutation.mutateAsync({ physical_address: addressPayload(normalizedForm) });
      }
      setForm(normalizedForm);
      setSavedForm(normalizedForm);
    } catch (error) {
      setFormError(errorMessage(error));
    }
  };

  const handleCancel = () => {
    setForm(savedForm);
    setFormError(null);
  };

  const handleApiKeysToggle = async () => {
    if (!canManage || !activeOrgUuid || updateOrganizationMutation.isPending) {
      return;
    }
    const next = !allowApiKeys;
    setAllowApiKeys(next);
    setSwitchError(null);
    try {
      await updateOrganizationMutation.mutateAsync({
        default_workspace_settings: {
          enable_api_keys: next,
        },
      });
      setSavedAllowApiKeys(next);
    } catch (error) {
      setAllowApiKeys(savedAllowApiKeys);
      setSwitchError(errorMessage(error));
    }
  };

  const organizationTitle = msg('nav.organization', 'Organization');

  if (!activeOrgUuid) {
    return (
      <section>
        <ResourcePageHeader contentGap="content" title={organizationTitle} />
        <p className="text-sm leading-5 text-muted-foreground">
          {msg('settings.organization.unavailable', 'No organization is available for this session.')}
        </p>
      </section>
    );
  }

  const isInitialLoading =
    (organizationQuery.isLoading || profileQuery.isLoading) && (!organizationQuery.data || !profileQuery.data);
  const loadError = organizationQuery.error ?? profileQuery.error;

  return (
    <section className="w-full max-w-3xl" data-testid="organization-settings-page">
      <ResourcePageHeader contentGap="content" title={organizationTitle} />
      <div className="space-y-7">
        <div className="space-y-7">
          {isInitialLoading ? (
            <div
              className="space-y-4"
              aria-label={msg('settings.organization.loading', 'Loading organization settings')}
            >
              <Skeleton className="h-10 w-[428px] max-w-full" />
              <Skeleton className="h-10 w-[428px] max-w-full" />
              <Skeleton className="h-10 w-[720px] max-w-full" />
            </div>
          ) : loadError ? (
            <OrganizationLoadError
              error={loadError}
              onRetry={() => {
                void organizationQuery.refetch();
                void profileQuery.refetch();
              }}
            />
          ) : (
            <>
              <OrganizationProfileFields
                form={form}
                readOnly={readOnly}
                addressValid={addressValid}
                organizationId={organizationId}
                copied={copied}
                onChange={setForm}
                onCopyId={copyOrganizationId}
              />

              <OrganizationSaveBar
                visible={canManage && isDirty}
                canSave={canSave}
                isSaving={isSaving}
                formError={formError}
                onSave={handleSave}
                onCancel={handleCancel}
              />
            </>
          )}
        </div>

        {!loadError ? (
          <div className="flex items-start justify-between gap-6 border-t-[0.5px] border-border pt-7">
            <div className="max-w-[760px]">
              <h2 className="text-sm font-medium text-foreground">
                {msg('settings.organization.allowApiKeys', 'Allow creating new API keys in default workspace')}
              </h2>
              <p className="mt-2 text-sm leading-6 text-muted-foreground">
                {msg(
                  'settings.organization.allowApiKeysDescription',
                  'Allow users to create new API keys in the default workspace. Disabling this setting does not affect existing API keys or disable Workbench usage.',
                )}
              </p>
              {switchError ? (
                <Alert variant="destructive" className="mt-3">
                  <AlertDescription>{switchError}</AlertDescription>
                </Alert>
              ) : null}
            </div>
            <Switch
              checked={allowApiKeys}
              aria-label={msg('settings.organization.allowApiKeys', 'Allow creating new API keys in default workspace')}
              className="mt-1"
              disabled={readOnly || updateOrganizationMutation.isPending}
              onCheckedChange={() => void handleApiKeysToggle()}
            />
          </div>
        ) : null}
      </div>
    </section>
  );
}

function OrganizationLoadError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const { msg } = useI18n();
  return (
    <Alert variant="destructive" className="[overflow-wrap:anywhere]">
      <AlertDescription className="flex flex-col gap-3">
        <p>{msg('settings.organization.loadError', 'Organization settings could not be loaded.')}</p>
        <p>{errorMessage(error)}</p>
        <div>
          <Button type="button" variant="outline" size="sm" onClick={onRetry}>
            {msg('common.retry', 'Retry')}
          </Button>
        </div>
      </AlertDescription>
    </Alert>
  );
}

function OrganizationProfileFields({
  form,
  readOnly,
  addressValid,
  organizationId,
  copied,
  onChange,
  onCopyId,
}: {
  form: FormState;
  readOnly: boolean;
  addressValid: boolean;
  organizationId: string;
  copied: boolean;
  onChange: (updater: (current: FormState) => FormState) => void;
  onCopyId: () => void;
}) {
  const { msg } = useI18n();
  return (
    <>
      <Field className="max-w-[428px] gap-2">
        <FieldLabel htmlFor="organization-name">{msg('settings.organization.name', 'Organization name')}</FieldLabel>
        <TextInput
          id="organization-name"
          value={form.name}
          disabled={readOnly}
          onChange={(name) => onChange((current) => ({ ...current, name }))}
        />
      </Field>

      <div className="space-y-6">
        <div className="text-sm font-medium text-foreground">
          {msg('settings.organization.addressTitle', 'Primary business address')}
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <TextInput
            aria-label={msg('settings.organization.line1', 'Primary business address line 1')}
            placeholder={msg('settings.organization.line1Placeholder', 'Line 1')}
            value={form.line1}
            disabled={readOnly}
            onChange={(line1) => onChange((current) => ({ ...current, line1 }))}
          />
          <TextInput
            aria-label={msg('settings.organization.line2', 'Primary business address line 2')}
            placeholder={msg('settings.organization.line2Placeholder', 'Line 2')}
            value={form.line2}
            disabled={readOnly}
            onChange={(line2) => onChange((current) => ({ ...current, line2 }))}
          />
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <Field className="gap-2">
            <FieldLabel htmlFor="organization-country">{msg('settings.organization.country', 'Country')}</FieldLabel>
            <CountryCombobox
              value={form.country}
              disabled={readOnly}
              onChange={(country) => onChange((current) => ({ ...current, country }))}
            />
          </Field>
          <TextField
            id="state"
            label={msg('settings.organization.state', 'State or province')}
            value={form.state}
            disabled={readOnly}
            onChange={(state) => onChange((current) => ({ ...current, state }))}
          />
          <TextField
            id="city"
            label={msg('settings.organization.city', 'City')}
            value={form.city}
            disabled={readOnly}
            onChange={(city) => onChange((current) => ({ ...current, city }))}
          />
          <TextField
            id="postal-code"
            label={msg('settings.organization.postalCode', 'Postal code')}
            value={form.postalCode}
            disabled={readOnly}
            onChange={(postalCode) => onChange((current) => ({ ...current, postalCode }))}
          />
        </div>

        {!addressValid ? (
          <Alert variant="destructive">
            <AlertDescription>
              {msg(
                'settings.organization.addressInvalid',
                'Enter line 1, country, state, city, and postal code, or leave the address blank.',
              )}
            </AlertDescription>
          </Alert>
        ) : null}
      </div>

      <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
        <span>{msg('settings.organization.id', 'Organization ID: {id}', { id: organizationId })}</span>
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          className="text-muted-foreground hover:text-foreground"
          aria-label={msg('settings.organization.copyId', 'Copy Organization ID')}
          onClick={onCopyId}
        >
          <Copy className="size-3.5" aria-hidden />
        </Button>
        {copied ? <span className="text-primary">{msg('common.copied', 'Copied')}</span> : null}
      </div>
    </>
  );
}

function OrganizationSaveBar({
  visible,
  canSave,
  isSaving,
  formError,
  onSave,
  onCancel,
}: {
  visible: boolean;
  canSave: boolean;
  isSaving: boolean;
  formError: string | null;
  onSave: () => void;
  onCancel: () => void;
}) {
  const { msg } = useI18n();
  if (!visible) {
    return formError ? (
      <Alert variant="destructive">
        <AlertDescription>{formError}</AlertDescription>
      </Alert>
    ) : null;
  }
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-3">
        <Button type="button" size="lg" disabled={!canSave} onClick={onSave}>
          <Save className="size-4" aria-hidden />
          {isSaving ? msg('settings.organization.saving', 'Saving') : msg('common.saveChanges', 'Save changes')}
        </Button>
        <Button type="button" variant="outline" size="lg" onClick={onCancel}>
          <X className="size-4" aria-hidden />
          {msg('common.cancel', 'Cancel')}
        </Button>
      </div>
      {formError ? (
        <Alert variant="destructive">
          <AlertDescription>{formError}</AlertDescription>
        </Alert>
      ) : null}
    </div>
  );
}

function TextField({
  id,
  label,
  value,
  disabled,
  onChange,
}: {
  id: string;
  label: string;
  value: string;
  disabled?: boolean;
  onChange: (value: string) => void;
}) {
  return (
    <Field className="gap-2">
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <TextInput id={id} value={value} disabled={disabled} onChange={onChange} />
    </Field>
  );
}

function TextInput({
  value,
  onChange,
  ...props
}: {
  value: string;
  onChange: (value: string) => void;
} & Omit<InputHTMLAttributes<HTMLInputElement>, 'onChange' | 'value'>) {
  return <Input {...props} value={value} onChange={(event) => onChange(event.target.value)} className="h-9 px-3" />;
}

function CountryCombobox({
  value,
  disabled,
  onChange,
}: {
  value: string;
  disabled?: boolean;
  onChange: (value: string) => void;
}) {
  const { msg } = useI18n();
  const countryOptions = [
    { value: 'US', label: msg('settings.organization.country.us', 'United States') },
    { value: 'CA', label: msg('settings.organization.country.ca', 'Canada') },
    { value: 'GB', label: msg('settings.organization.country.gb', 'United Kingdom') },
  ];
  return (
    <Select<string>
      value={value || null}
      items={countryOptions}
      disabled={disabled}
      onValueChange={(nextValue) => {
        if (nextValue !== null) {
          onChange(nextValue);
        }
      }}
    >
      <SelectTrigger
        id="organization-country"
        aria-label={msg('settings.organization.country', 'Country')}
        disabled={disabled}
        className="h-9 w-full px-3"
      >
        <SelectValue placeholder={msg('settings.organization.select', 'Select')} />
      </SelectTrigger>
      <SelectContent alignItemWithTrigger={false} className="min-w-[208px]">
        {countryOptions.map((option) => (
          <SelectItem key={option.value} value={option.value} label={option.label}>
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

function formFromOrganization(organization: Organization, profile: OrganizationProfile): FormState {
  const address = profile.physical_address;
  return {
    name: organization.name ?? '',
    line1: address?.line1 ?? '',
    line2: address?.line2 ?? '',
    country: address?.country ?? '',
    state: address?.state ?? '',
    city: address?.city ?? '',
    postalCode: address?.postal_code ?? '',
  };
}

function normalizeForm(form: FormState): FormState {
  return {
    name: form.name.trim(),
    line1: form.line1.trim(),
    line2: form.line2.trim(),
    country: form.country.trim(),
    state: form.state.trim(),
    city: form.city.trim(),
    postalCode: form.postalCode.trim(),
  };
}

function sameForm(left: FormState, right: FormState) {
  return (
    left.name === right.name &&
    left.line1 === right.line1 &&
    left.line2 === right.line2 &&
    left.country === right.country &&
    left.state === right.state &&
    left.city === right.city &&
    left.postalCode === right.postalCode
  );
}

function isAddressValid(form: FormState) {
  const hasAnyAddressValue = Boolean(
    form.line1 || form.line2 || form.country || form.state || form.city || form.postalCode,
  );
  if (!hasAnyAddressValue) {
    return true;
  }
  return Boolean(form.line1 && form.country && form.state && form.city && form.postalCode);
}

function addressPayload(form: FormState): OrganizationPhysicalAddress | null {
  if (!form.line1 && !form.line2 && !form.country && !form.state && !form.city && !form.postalCode) {
    return null;
  }
  return {
    line1: form.line1,
    line2: form.line2 || null,
    country: form.country,
    state: form.state,
    city: form.city,
    postal_code: form.postalCode,
  };
}

function sameAddressPayload(left: OrganizationPhysicalAddress | null, right: OrganizationPhysicalAddress | null) {
  return JSON.stringify(left) === JSON.stringify(right);
}

function organizationAllowsApiKeys(organization: Organization) {
  return organization.settings?.default_workspace_settings?.enable_api_keys !== false;
}

function errorMessage(error: unknown) {
  if (error && typeof error === 'object' && 'message' in error && typeof error.message === 'string') {
    return error.message;
  }
  return 'Something went wrong. Try again.';
}
