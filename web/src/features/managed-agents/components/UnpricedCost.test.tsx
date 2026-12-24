import { afterEach, expect, test } from 'bun:test';
import { I18nProvider } from '@/shared/i18n';
import { UnpricedCost } from './UnpricedCost';

const { cleanup, render, screen } = await import('@testing-library/react');

afterEach(() => cleanup());

test('未定价模型显示破折号并说明原因', () => {
  render(
    <I18nProvider initialLocale="zh-CN">
      <UnpricedCost />
    </I18nProvider>,
  );
  expect(screen.getByLabelText('模型缺少定价').textContent).toBe('—');
});

test('未定价提示可通过键盘聚焦', () => {
  render(
    <I18nProvider initialLocale="en">
      <UnpricedCost />
    </I18nProvider>,
  );
  const trigger = screen.getByLabelText('Model has no list price');
  trigger.focus();
  expect(document.activeElement).toBe(trigger);
});
