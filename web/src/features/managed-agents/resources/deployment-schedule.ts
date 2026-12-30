import { CronExpressionParser } from 'cron-parser';
import { DateTime } from 'luxon';

export {
  cronToSchedule,
  scheduleFrequencies,
  scheduleToCron,
  type ScheduleControls,
  type ScheduleFrequency,
} from './deployment-schedule-parse';

export type SchedulePreview = { runs: Date[]; error: 'cron' | 'timezone' | null };

function hasUnsupportedCronSyntax(expression: string): boolean {
  const fields = expression.trim().split(/\s+/);
  // Same character filter as deploymentjobs.Parse: L W # ? @. THU is allowed; WED/JUL are not.
  if (fields.length !== 5 || /[LW#?@]/.test(expression)) return true;
  return fields.some((field) => field.split(/[,/]/).some((token) => token === 'H' || /^H\(.*\)$/.test(token)));
}

export function previewSchedule(expression: string, timezone: string, now = new Date()): SchedulePreview {
  try {
    if (!timezone || timezone === 'Local') throw new Error('Invalid timezone');
    new Intl.DateTimeFormat('en', { timeZone: timezone }).format(now);
  } catch {
    return { runs: [], error: 'timezone' };
  }
  try {
    if (hasUnsupportedCronSyntax(expression)) throw new Error('Invalid cron');
    return { runs: nextScheduleRuns(expression, timezone, now), error: null };
  } catch {
    return { runs: [], error: 'cron' };
  }
}

// Iterate calendar occurrences in UTC, then resolve the wall clock in the selected zone.
// This matches robfig: skip nonexistent times and include both offsets of a repeated time.
function nextScheduleRuns(expression: string, timezone: string, now: Date): Date[] {
  const localNow = DateTime.fromJSDate(now, { zone: timezone });
  const offsets = [localNow.minus({ days: 1 }).offset, localNow.offset, localNow.plus({ days: 1 }).offset];
  const overlap = Math.max(...offsets) - Math.min(...offsets);
  const start = localNow.setZone('UTC', { keepLocalTime: true }).minus({ minutes: overlap });
  const interval = CronExpressionParser.parse(expression, { tz: 'UTC', currentDate: start.toJSDate() });
  const runs: number[] = [];
  for (;;) {
    const wall = DateTime.fromJSDate(interval.next().toDate(), { zone: 'UTC' });
    const resolved = wall.setZone(timezone, { keepLocalTime: true });
    // Luxon moves nonexistent wall times forward. They are not runs under our API contract.
    if (resolved.hour !== wall.hour || resolved.day !== wall.day || resolved.minute !== wall.minute) continue;
    const candidates = resolved
      .getPossibleOffsets()
      .map((date) => date.toMillis())
      .sort((a, b) => a - b);
    if (runs.length >= 5 && candidates[0] > runs[4]) return runs.slice(0, 5).map((time) => new Date(time));
    runs.push(...candidates.filter((time) => time > now.getTime()));
    runs.sort((a, b) => a - b);
  }
}
