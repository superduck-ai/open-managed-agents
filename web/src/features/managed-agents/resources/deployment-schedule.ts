import { CronExpressionParser } from 'cron-parser';

export const scheduleFrequencies = ['minute', 'hour', 'daily', 'weekdays', 'weekly', 'custom'] as const;
export type ScheduleFrequency = (typeof scheduleFrequencies)[number];
export type ScheduleControls = { frequency: ScheduleFrequency; time: string; day: string };

type WallClockParts = {
  year: number;
  month: number;
  day: number;
  hour: number;
  minute: number;
};

const DAY_MS = 24 * 60 * 60 * 1000;
const MINUTE_MS = 60 * 1000;

export function scheduleToCron({ frequency, time, day }: ScheduleControls): string {
  if (frequency === 'minute') return '* * * * *';
  const [hour, minute] = time.split(':').map(Number);
  if (!/^\d{2}:\d{2}$/.test(time) || hour > 23 || minute > 59) return '';
  switch (frequency) {
    case 'hour':
      return `${minute} * * * *`;
    case 'daily':
      return `${minute} ${hour} * * *`;
    case 'weekdays':
      return `${minute} ${hour} * * 1-5`;
    case 'weekly':
      return `${minute} ${hour} * * ${day}`;
    case 'custom':
      return '';
  }
}

export function cronToSchedule(expression: string): ScheduleControls {
  const fallback: ScheduleControls = { frequency: 'custom', time: '09:00', day: '1' };
  const fields = expression.trim().split(/\s+/);
  if (fields.length !== 5) return fallback;
  const [minute, hour, date, month, day] = fields;
  if (date !== '*' || month !== '*') return fallback;
  if (expression.trim() === '* * * * *') return { ...fallback, frequency: 'minute' };
  if (!/^\d{1,2}$/.test(minute) || Number(minute) > 59) return fallback;
  const time = `${hour === '*' ? '09' : hour.padStart(2, '0')}:${minute.padStart(2, '0')}`;
  if (hour === '*' && day === '*') return { ...fallback, frequency: 'hour', time };
  if (!/^\d{1,2}$/.test(hour) || Number(hour) > 23) return fallback;
  if (day === '*') return { ...fallback, frequency: 'daily', time };
  if (day === '1-5') return { ...fallback, frequency: 'weekdays', time };
  if (/^[0-7]$/.test(day)) return { frequency: 'weekly', time, day: String(Number(day) % 7) };
  return fallback;
}

export type SchedulePreview = { runs: Date[]; error: 'cron' | 'timezone' | null };

function hasUnsupportedCronSyntax(expression: string): boolean {
  const fields = expression.trim().split(/\s+/);
  if (fields.length !== 5 || /[LW#?@]/.test(expression)) return true;
  return fields.some((field) => field.split(/[,/]/).some((token) => token === 'H' || /^H\(.*\)$/.test(token)));
}

function zoneWallClockParts(formatter: Intl.DateTimeFormat, ms: number): WallClockParts {
  const parts = formatter.formatToParts(new Date(ms));
  let year = 0;
  let month = 0;
  let day = 0;
  let hour = 0;
  let minute = 0;
  for (const part of parts) {
    if (part.type === 'year') year = Number(part.value);
    else if (part.type === 'month') month = Number(part.value);
    else if (part.type === 'day') day = Number(part.value);
    else if (part.type === 'hour') hour = Number(part.value) % 24;
    else if (part.type === 'minute') minute = Number(part.value);
  }
  return { year, month, day, hour, minute };
}

function zoneOffsetMs(formatter: Intl.DateTimeFormat, ms: number): number {
  const wall = zoneWallClockParts(formatter, ms);
  const asUtc = Date.UTC(wall.year, wall.month - 1, wall.day, wall.hour, wall.minute, 0, 0);
  const floored = Math.floor(ms / MINUTE_MS) * MINUTE_MS;
  return asUtc - floored;
}

function matchesWallClock(actual: WallClockParts, target: WallClockParts): boolean {
  return (
    actual.year === target.year &&
    actual.month === target.month &&
    actual.day === target.day &&
    actual.hour === target.hour &&
    actual.minute === target.minute
  );
}

function resolveWallClockCandidates(formatter: Intl.DateTimeFormat, wallUtcDate: Date): number[] {
  const target: WallClockParts = {
    year: wallUtcDate.getUTCFullYear(),
    month: wallUtcDate.getUTCMonth() + 1,
    day: wallUtcDate.getUTCDate(),
    hour: wallUtcDate.getUTCHours(),
    minute: wallUtcDate.getUTCMinutes(),
  };
  const wallUtcMs = wallUtcDate.getTime();
  const sampleOffsets = [
    zoneOffsetMs(formatter, wallUtcMs - DAY_MS),
    zoneOffsetMs(formatter, wallUtcMs),
    zoneOffsetMs(formatter, wallUtcMs + DAY_MS),
  ];
  const uniqueOffsets = [...new Set(sampleOffsets)];
  const candidates: number[] = [];
  for (const offset of uniqueOffsets) {
    const candidateMs = wallUtcMs - offset;
    if (matchesWallClock(zoneWallClockParts(formatter, candidateMs), target) && !candidates.includes(candidateMs)) {
      candidates.push(candidateMs);
    }
  }
  return candidates.sort((a, b) => a - b);
}

export function previewSchedule(expression: string, timezone: string, now = new Date()): SchedulePreview {
  let formatter: Intl.DateTimeFormat;
  try {
    if (!timezone || timezone === 'Local') throw new Error('Invalid timezone');
    formatter = new Intl.DateTimeFormat('en-US', {
      timeZone: timezone,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
    });
    formatter.format(now);
  } catch {
    return { runs: [], error: 'timezone' };
  }
  try {
    if (hasUnsupportedCronSyntax(expression)) throw new Error('Invalid cron');
    return { runs: nextScheduleRuns(expression, formatter, now), error: null };
  } catch {
    return { runs: [], error: 'cron' };
  }
}

function nextScheduleRuns(expression: string, formatter: Intl.DateTimeFormat, now: Date): Date[] {
  const nowMs = now.getTime();
  const localNow = zoneWallClockParts(formatter, nowMs);
  const offsets = [
    zoneOffsetMs(formatter, nowMs - DAY_MS),
    zoneOffsetMs(formatter, nowMs),
    zoneOffsetMs(formatter, nowMs + DAY_MS),
  ];
  const overlapMs = Math.max(...offsets) - Math.min(...offsets);
  const localWallUtcMs = Date.UTC(
    localNow.year,
    localNow.month - 1,
    localNow.day,
    localNow.hour,
    localNow.minute,
    now.getUTCSeconds(),
    now.getUTCMilliseconds(),
  );
  const start = new Date(localWallUtcMs - overlapMs);
  const interval = CronExpressionParser.parse(expression, { tz: 'UTC', currentDate: start });
  const runs: number[] = [];
  for (;;) {
    const candidates = resolveWallClockCandidates(formatter, interval.next().toDate());
    if (!candidates.length) continue;
    if (runs.length >= 5 && candidates[0] > runs[4]) return runs.slice(0, 5).map((time) => new Date(time));
    for (const time of candidates) {
      if (time > nowMs && !runs.includes(time)) {
        runs.push(time);
      }
    }
    runs.sort((a, b) => a - b);
  }
}
