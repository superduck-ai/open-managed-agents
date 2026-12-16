import { afterEach, expect, test } from 'bun:test';
import { I18nProvider } from '@/shared/i18n';
import { SessionSandboxCostCell } from './SessionSandboxCostCell';

const { cleanup, render, screen } = await import('@testing-library/react');

afterEach(() => cleanup());

test('usage 没有 sandbox_cost 时显示破折号', () => {
  render(
    <I18nProvider initialLocale="en">
      <SessionSandboxCostCell usage={{ list_cost: { amount: '1.000000', currency: 'USD' } }} />
    </I18nProvider>,
  );
  expect(screen.getByText('—')).toBeTruthy();
});

test('预估金额带约等号并按返回币种展示', () => {
  render(
    <I18nProvider initialLocale="zh-CN">
      <SessionSandboxCostCell
        usage={{
          sandbox_cost: { amount: '0.420000', currency: 'CNY', provisional: true, as_of: '2026-12-09T08:00:00Z' },
        }}
      />
    </I18nProvider>,
  );
  const cell = screen.getByText('≈¥0.420000');
  expect(cell.getAttribute('title')).toBe('预估');
});

test('final 金额不带预估标记', () => {
  render(
    <I18nProvider initialLocale="zh-CN">
      <SessionSandboxCostCell
        usage={{
          sandbox_cost: { amount: '1.500000', currency: 'CNY', provisional: false, as_of: '2026-12-09T08:00:00Z' },
        }}
      />
    </I18nProvider>,
  );
  expect(screen.getByText('¥1.500000').getAttribute('title')).toBeNull();
});
