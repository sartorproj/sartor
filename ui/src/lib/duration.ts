const UNITS: Array<[minutes: number, name: string]> = [
  [1440, 'day'],
  [60, 'hour'],
  [1, 'minute'],
];

/** "168h", "7d" or the "168h0m0s" of Go; undefined for other text. */
export function minutesOf(duration: string): number | undefined {
  const m = /^(?=\d)(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(duration.trim());
  return m ? Number(m[1] ?? 0) * 10_080 + Number(m[2] ?? 0) * 1440 + Number(m[3] ?? 0) * 60 + Number(m[4] ?? 0) + Number(m[5] ?? 0) / 60 : undefined;
}

/** "7 days", "24 hours", "90 minutes"; other text, and what isn't in whole minutes, as it was sent. */
export function durationText(duration: string): string {
  const minutes = minutesOf(duration);
  const unit = minutes && UNITS.find(([size, name]) => minutes % size === 0 && !(name === 'day' && minutes === size));
  if (!minutes || !unit) return duration;
  const count = minutes / unit[0];
  return `${count} ${unit[1]}${count === 1 ? '' : 's'}`;
}
