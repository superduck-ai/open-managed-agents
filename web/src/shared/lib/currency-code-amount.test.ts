import { expect, test } from 'bun:test';
import { formatCurrencyCodeAmount } from './currency-code-amount';

test('shows the currency code and six decimals so small amounts stay visible', () => {
  expect(formatCurrencyCodeAmount(1.25, 'CNY', 'en')).toBe('CNY 1.250000');
  expect(formatCurrencyCodeAmount(0.0012, 'USD', 'zh-CN')).toBe('USD 0.001200');
});
