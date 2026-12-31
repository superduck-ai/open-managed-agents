export const scheduleFrequencies = ['minute', 'hour', 'daily', 'weekdays', 'weekly', 'custom'] as const;
export type ScheduleFrequency = (typeof scheduleFrequencies)[number];
export type ScheduleControls = { frequency: ScheduleFrequency; time: string; day: string };
export type SchedulePreview = { runs: Date[]; error: 'cron' | 'timezone' | null };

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
