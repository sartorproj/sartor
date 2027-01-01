import { Fragment } from 'react';
import { changeTone, TONE_TEXT } from '@/lib/format';

/** How requests changed, each resource in the colour of its own direction. */
export function Changes({ sizes, format }: { sizes: Array<{ change?: number; unit: string }>; format: (change: number) => string }) {
  return sizes.map(
    ({ change, unit }, i) =>
      change !== undefined && (
        <Fragment key={unit}>
          {i > 0 && ' · '}
          <span className={TONE_TEXT[changeTone(change)]}>
            {format(change)} {unit}
          </span>
        </Fragment>
      ),
  );
}
