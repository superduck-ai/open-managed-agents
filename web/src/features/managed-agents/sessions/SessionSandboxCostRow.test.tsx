import { afterEach, expect, test } from 'bun:test';
import type { ReactElement } from 'react';
import { I18nProvider } from '@/shared/i18n';
import { SessionSandboxCostRow } from './SessionSandboxCostRow';

const { cleanup, render, screen } = await import('@testing-library/react');

afterEach(() => cleanup());

function show(element: ReactElement) {
  render(<I18nProvider initialLocale="zh-CN">{element}</I18nProvider>);
}

test('没有费用时不显示', () => {
  show(<SessionSandboxCostRow cost={null} />);
  expect(screen.queryByText('沙箱成本')).toBeNull();
});

test('暂估金额带约等号', () => {
  show(<SessionSandboxCostRow cost={{ amount: 0.42, currency: 'CNY', provisional: true }} />);
  expect(screen.getByText('沙箱成本')).toBeTruthy();
  expect(screen.getByText('≈CNY 0.420000').getAttribute('title')).toBe('预估');
});

test('定稿金额不带标记', () => {
  show(<SessionSandboxCostRow cost={{ amount: 1.5, currency: 'CNY', provisional: false }} />);
  expect(screen.getByText('CNY 1.500000').getAttribute('title')).toBeNull();
});
