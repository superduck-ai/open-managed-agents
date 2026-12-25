import { expect, test } from 'bun:test';
import {
  buildSpecKey,
  defaultPrebuildStage,
  packagesKey,
  prebuildAction,
  prebuildFailure,
  prebuildIsActive,
  prebuildStepState,
  type EnvironmentPrebuild,
} from './prebuild';

test('package identity ignores manager grouping but preserves versions and installation order', () => {
  const packages = [
    { manager: 'pip', value: 'numpy' },
    { manager: 'npm', value: 'is-number@7.0.0' },
  ];
  expect(packagesKey(packages)).toBe(packagesKey([...packages].reverse()));
  expect(packagesKey(packages)).not.toBe(packagesKey([{ ...packages[1], value: 'is-number@6' }, packages[0]]));
  expect(
    packagesKey([
      { manager: 'pip', value: 'a' },
      { manager: 'pip', value: 'b' },
    ]),
  ).not.toBe(
    packagesKey([
      { manager: 'pip', value: 'b' },
      { manager: 'pip', value: 'a' },
    ]),
  );
  expect(packagesKey([{ manager: 'pip', value: '  ' }])).toBe(packagesKey([]));
});

test('completed stages remain complete while failures and uncertainty stop polling', () => {
  for (const [stage, state, image, template, active] of [
    ['image', 'failed', 'failed', 'idle', false],
    ['template', 'unknown', 'ready', 'unknown', false],
    ['image', 'cancelled', 'cancelled', 'idle', false],
    ['image', 'queued', 'queued', 'idle', true],
    ['template', 'running', 'ready', 'running', true],
    ['template', 'canceling', 'ready', 'canceling', true],
    ['template', 'ready', 'ready', 'ready', false],
  ] as const) {
    const prebuild = { stage, state } as EnvironmentPrebuild;
    expect(prebuildStepState(prebuild, 'image')).toBe(image);
    expect(prebuildStepState(prebuild, 'template')).toBe(template);
    expect(prebuildIsActive(state)).toBe(active);
  }
});

test('build spec identity covers packages, init script and resources but not variables', () => {
  const base = {
    name: 'env',
    description: '',
    networkType: 'unrestricted' as const,
    allowMcpServers: false,
    allowPackageManagers: false,
    allowedHostsText: '',
    packages: [{ manager: 'pip', value: ' ' }],
    metadataRows: [],
    initScript: '',
    environmentRows: [],
    resources: { cpu: '', memory: '', disk: '' },
    runtimes: {},
  };
  expect(buildSpecKey(base)).toBe('');
  expect(buildSpecKey({ ...base, environmentRows: [{ key: 'MODE', value: 'test' }] })).toBe('');
  const scripted = buildSpecKey({ ...base, initScript: 'make' });
  expect(scripted).not.toBe('');
  expect(buildSpecKey({ ...base, initScript: ' make \n' })).toBe(scripted);
  expect(buildSpecKey({ ...base, initScript: 'make', resources: { cpu: '2000', memory: '', disk: '' } })).not.toBe(
    scripted,
  );
  const java = buildSpecKey({ ...base, runtimes: { java: '17' } });
  expect(java).not.toBe('');
  expect(buildSpecKey({ ...base, runtimes: { java: '21' } })).not.toBe(java);
  expect(buildSpecKey({ ...base, initScript: 'make', runtimes: { java: '17' } })).not.toBe(scripted);
});

test('a skipped image stage is reported as skipped rather than complete', () => {
  const prebuild = { stage: 'template', state: 'running', imageSkipped: true } as EnvironmentPrebuild;
  expect(prebuildStepState(prebuild, 'image')).toBe('skipped');
  expect(prebuildStepState(prebuild, 'template')).toBe('running');
});

test('the dialog offers one action that matches the server capabilities', () => {
  const action = (fields: Partial<EnvironmentPrebuild>) =>
    prebuildAction({ canCancel: false, canRebuild: false, canStart: false, ...fields } as EnvironmentPrebuild);
  expect(action({})).toBeNull();
  expect(action({ canCancel: true, canRebuild: true })).toBe('cancel');
  expect(action({ canRebuild: true, canStart: true })).toBe('rebuild');
  expect(action({ canStart: true })).toBe('start');
});

test('failure reasons stay visible only for failed or unconfirmed builds', () => {
  const failure = (state: EnvironmentPrebuild['state']) =>
    prebuildFailure({ state, message: 'flow exited 1' } as EnvironmentPrebuild);
  expect(failure('failed')).toBe('flow exited 1');
  expect(failure('unknown')).toBe('flow exited 1');
  expect(failure('running')).toBe('');
  expect(failure('ready')).toBe('');
});

test('ready builds default to the image tab when template logs are unavailable', () => {
  expect(
    defaultPrebuildStage({
      stage: 'template',
      state: 'ready',
      hasImageLogs: true,
      hasTemplateLogs: false,
    } as EnvironmentPrebuild),
  ).toBe('image');
  expect(
    defaultPrebuildStage({
      stage: 'template',
      state: 'failed',
      hasImageLogs: true,
      hasTemplateLogs: false,
    } as EnvironmentPrebuild),
  ).toBe('template');
  expect(
    defaultPrebuildStage({
      stage: 'template',
      state: 'ready',
      hasImageLogs: false,
      hasTemplateLogs: false,
    } as EnvironmentPrebuild),
  ).toBe('template');
});
