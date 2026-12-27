export function formatCurrencyCodeAmount(amount: number, currency: string, locale: string) {
  const value = new Intl.NumberFormat(locale, { minimumFractionDigits: 6, maximumFractionDigits: 6 }).format(amount);
  return `${currency} ${value}`;
}
