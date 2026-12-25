import { StrictMode } from 'react';
import { afterEach, expect, mock, spyOn, test } from 'bun:test';
import { toast } from 'sonner';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderPlatformAdmin } from '../../../test/platform-admin';
import { PlatformAdminClient } from '../../../shared/api/platform-admin';
import { PlatformAdminContext } from '../context';
import { SystemSkillImportDialog } from './SystemSkillImportDialog';

const { cleanup, fireEvent, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const originalPicker = Object.getOwnPropertyDescriptor(window, 'showDirectoryPicker');
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  mock.restore();
  if (originalPicker) Object.defineProperty(window, 'showDirectoryPicker', originalPicker);
  else Reflect.deleteProperty(window, 'showDirectoryPicker');
});

function renderImport() {
  const client = new PlatformAdminClient(() => {});
  client.setCSRFToken('test-token');
  const onClose = mock();
  const onImported = mock(async () => {});
  renderPlatformAdmin(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}
    >
      <PlatformAdminContext.Provider
        value={{
          client,
          bootstrap: {
            account: { uuid: 'operator', name: 'Operator', email: 'test@example.com' },
            platform_access: { role: 'super_admin', permissions: ['platform:access', 'platform:skills:manage'] },
            csrf_token: 'test-token',
          },
        }}
      >
        <StrictMode>
          <SystemSkillImportDialog onClose={onClose} onImported={onImported} />
        </StrictMode>
      </PlatformAdminContext.Provider>
    </QueryClientProvider>,
  );
  return { onClose, onImported };
}

test('检查失败保留文件且禁止导入', async () => {
  globalThis.fetch = mock(async () =>
    Response.json({ error: { code: 'invalid_package', message: 'Missing SKILL.md' } }, { status: 400 }),
  ) as typeof fetch;
  renderImport();
  fireEvent.change(screen.getByLabelText('选择技能包'), { target: { files: [new File(['invalid'], 'broken.zip')] } });
  expect(await screen.findByText('Missing SKILL.md')).toBeTruthy();
  expect(screen.getByRole('button', { name: '导入', exact: true })).toHaveProperty('disabled', true);
  expect(screen.queryByRole('button', { name: '下一步' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '移除 broken.zip' }));
  expect(screen.queryByText('broken.zip')).toBeNull();
});
test('不支持目录接口时在点击事件内同步打开兼容选择框', () => {
  const inputClick = spyOn(window.HTMLInputElement.prototype, 'click');
  Object.defineProperty(window, 'showDirectoryPicker', { configurable: true, value: undefined });
  renderImport();
  fireEvent.click(screen.getByRole('button', { name: '选择技能文件夹' }));
  expect(inputClick).toHaveBeenCalledTimes(1);
});

test('取消原生目录选择后保持选择页，不出现错误或第二个选择框', async () => {
  const inputClick = spyOn(window.HTMLInputElement.prototype, 'click');
  Object.defineProperty(window, 'showDirectoryPicker', {
    configurable: true,
    value: mock(async () => {
      throw new DOMException('Cancelled', 'AbortError');
    }),
  });
  renderImport();
  fireEvent.click(screen.getByRole('button', { name: '选择技能文件夹' }));
  await waitFor(() => expect(window.showDirectoryPicker).toHaveBeenCalled());
  expect(inputClick).not.toHaveBeenCalled();
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.queryByRole('button', { name: '导入', exact: true })).toBeNull();
});

test('选择空文件夹时提示缺少 SKILL.md 并停留在选择步骤', async () => {
  Object.defineProperty(window, 'showDirectoryPicker', {
    configurable: true,
    value: mock(async () => ({
      name: 'empty-demo',
      async *values() {},
    })),
  });
  renderImport();
  fireEvent.click(screen.getByRole('button', { name: '选择技能文件夹' }));
  expect(await screen.findByText('技能文件夹根目录缺少 SKILL.md。')).toBeTruthy();
  expect(screen.queryByRole('button', { name: '导入', exact: true })).toBeNull();
});

test('原生目录选择后复用检查和配置步骤，点击导入前不提交', async () => {
  const bodies: FormData[] = [];
  Object.defineProperty(window, 'showDirectoryPicker', {
    configurable: true,
    value: mock(async () => ({
      name: 'demo',
      async *values() {
        yield { kind: 'file', name: 'SKILL.md', getFile: async () => new File(['# Demo'], 'SKILL.md') };
      },
    })),
  });
  globalThis.fetch = mock(async (url: RequestInfo | URL, options?: RequestInit) => {
    bodies.push(options?.body as FormData);
    return Response.json(
      String(url).endsWith('/inspect')
        ? { name: 'demo', existing: null }
        : { skill: { id: 'demo', revision: 1 }, duplicate: false },
    );
  }) as typeof fetch;
  const { onImported } = renderImport();
  fireEvent.click(screen.getByRole('button', { name: '选择技能文件夹' }));
  await screen.findByText('检查通过');
  expect(bodies).toHaveLength(1);
  expect(await (bodies[0].get('files[]') as File).text()).toBe('# Demo');
  fireEvent.click(screen.getByRole('button', { name: '导入', exact: true }));
  await waitFor(() => expect(onImported).toHaveBeenCalledWith('demo'));
  expect(bodies).toHaveLength(2);
});
test('重复导入使用中文提示，正常完成导入流程', async () => {
  const info = spyOn(toast, 'info');
  globalThis.fetch = mock(async (url: RequestInfo | URL) =>
    Response.json(
      String(url).endsWith('/inspect')
        ? { name: 'demo', existing: null }
        : { skill: { id: 'demo', revision: 1 }, duplicate: true },
    ),
  ) as typeof fetch;
  const { onImported } = renderImport();
  fireEvent.change(screen.getByLabelText('选择技能包'), { target: { files: [new File(['zip'], 'demo.zip')] } });
  await screen.findByText('检查通过');
  fireEvent.click(screen.getByRole('button', { name: '导入', exact: true }));
  await waitFor(() => expect(info).toHaveBeenCalledWith('该版本已存在，内容未更改。'));
  await waitFor(() => expect(onImported).toHaveBeenCalledWith('demo'));
});
test('统一两步导入传递图标，省略版本和草稿配置', async () => {
  const bodies: FormData[] = [];
  globalThis.fetch = mock(async (url: RequestInfo | URL, options?: RequestInit) => {
    if (String(url).endsWith('/inspect')) return Response.json({ name: 'demo', existing: null });
    bodies.push(options?.body as FormData);
    return Response.json({ skill: { id: 'demo', revision: 1 }, duplicate: false });
  }) as typeof fetch;
  const { onImported } = renderImport();
  fireEvent.change(screen.getByLabelText('选择技能包'), { target: { files: [new File(['zip'], 'demo.zip')] } });
  expect(await screen.findByText('检查通过')).toBeTruthy();
  expect(bodies).toHaveLength(0);
  expect(screen.queryByRole('checkbox')).toBeNull();
  expect(screen.queryByLabelText(/版本/)).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '更换demo图标' }));
  fireEvent.click(screen.getByRole('button', { name: '文档', exact: true }));
  fireEvent.click(screen.getByRole('button', { name: '导入', exact: true }));
  await waitFor(() => expect(onImported).toHaveBeenCalledWith('demo'));
  expect(bodies).toHaveLength(1);
  expect(bodies[0].get('icon_key')).toBe('file-text');
  expect(bodies[0].get('version')).toBeNull();
  expect(bodies[0].get('publish')).toBeNull();
  expect(bodies[0].get('revision')).toBeNull();
});
test('批量部分失败后只重试失败包', async () => {
  let writes = 0;
  globalThis.fetch = mock(async (url: RequestInfo | URL) => {
    if (String(url).endsWith('/inspect')) {
      return Response.json({
        name: 'demo',
        existing: { id: 'demo', display_title: 'Demo' },
      });
    }
    writes++;
    if (writes === 2)
      return Response.json({ error: { code: 'unavailable', message: 'Temporary failure' } }, { status: 503 });
    return Response.json({ skill: { id: 'demo' }, duplicate: false });
  }) as typeof fetch;
  const { onClose } = renderImport();
  fireEvent.change(screen.getByLabelText('选择技能包'), {
    target: { files: [new File(['one'], 'one.zip'), new File(['two'], 'two.zip')] },
  });
  await waitFor(() => expect(screen.getAllByText('检查通过')).toHaveLength(2));
  fireEvent.click(screen.getByRole('button', { name: '导入', exact: true }));
  expect(await screen.findByText('Temporary failure')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: '重试' }));
  await waitFor(() => expect(screen.queryByText('Temporary failure')).toBeNull());
  fireEvent.click(screen.getByRole('button', { name: '导入', exact: true }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(writes).toBe(3);
});

test('允许 9 MiB 技能包进入检查并拦截超过 30 MiB 的包', async () => {
  const inspectCalls: string[] = [];
  globalThis.fetch = mock(async (url: RequestInfo | URL) => {
    inspectCalls.push(String(url));
    return Response.json({ name: 'demo', existing: null });
  }) as typeof fetch;
  const makeSizedFile = (name: string, size: number) => {
    const file = new File(['zip'], name);
    Object.defineProperty(file, 'size', { value: size });
    return file;
  };
  renderImport();
  fireEvent.change(screen.getByLabelText('选择技能包'), {
    target: { files: [makeSizedFile('nine.zip', 9 * 1024 * 1024)] },
  });
  await screen.findByText('检查通过');
  expect(inspectCalls).toHaveLength(1);
  fireEvent.click(screen.getByRole('button', { name: '移除 nine.zip' }));
  fireEvent.change(screen.getByLabelText('选择技能包'), {
    target: { files: [makeSizedFile('huge.zip', 30 * 1024 * 1024 + 1)] },
  });
  expect(await screen.findByText('技能包超过最大大小限制。')).toBeTruthy();
  expect(inspectCalls).toHaveLength(1);
});
