import { afterEach, expect, test } from 'bun:test';
import { I18nProvider } from '@/shared/i18n';
import { SessionSandboxCostRow } from './SessionSandboxCostRow';

const { cleanup, render, screen } = await import('@testing-library/react');

afterEach(() => cleanup());

test('usage 没有 sandbox_cost 时不渲染', () => {
  render(
    <I18nProvider initialLocale="en">
      <SessionSandboxCostRow usage={{ list_cost: { amount: '1.000000', currency: 'USD' } }} />
    </I18nProvider>,
  );
  expect(screen.queryByText('Sandbox cost')).toBeNull();
});

test('按返回币种单独展示沙箱成本并标注预估', () => {
  render(
    <I18nProvider initialLocale="zh-CN">
      <SessionSandboxCostRow
        usage={{
          sandbox_cost: { amount: '1.250000', currency: 'CNY', provisional: true, as_of: '2026-12-09T08:00:00Z' },
        }}
      />
    </I18nProvider>,
  );
  expect(screen.getByText('沙箱成本')).toBeTruthy();
  expect(screen.getByText('预估')).toBeTruthy();
  expect(screen.getByText('¥1.250000')).toBeTruthy();
});
