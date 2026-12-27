export type SessionSandboxCost = {
  amount: number;
  currency: string;
  provisional: boolean;
};

export function sessionSandboxCost(usage: unknown): SessionSandboxCost | null {
  if (!usage || typeof usage !== 'object') {
    return null;
  }
  const value = (usage as { sandbox_cost?: unknown }).sandbox_cost;
  if (!value || typeof value !== 'object') {
    return null;
  }
  const cost = value as { amount?: unknown; currency?: unknown; provisional?: unknown };
  const amount = typeof cost.amount === 'string' ? Number(cost.amount) : Number.NaN;
  if (!Number.isFinite(amount) || typeof cost.currency !== 'string' || !/^[A-Z]{3}$/.test(cost.currency)) {
    return null;
  }
  return { amount, currency: cost.currency, provisional: cost.provisional === true };
}
