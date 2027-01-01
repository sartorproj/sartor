import { afterAll, expect, spyOn, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import { apiV2 } from './api';
import type { Schemas } from './client';
import { alertLogsQuery, alertQuery } from './queries';

const alert = { id: 'a', generation: 1, title: 'Slow' } as Schemas['AlertDetail'];
const getLogs = spyOn(apiV2, 'getAlertLogs').mockResolvedValue({ status: 'ready', items: [] });
const getAlert = spyOn(apiV2, 'getAlert');
afterAll(() => {
  getLogs.mockRestore();
  getAlert.mockRestore();
});

test('an alert that is read with its logs does not come back after the cache was cleared', async () => {
  const client = new QueryClient();
  const answer = Promise.withResolvers<Schemas['AlertDetail']>();
  const asked = Promise.withResolvers<void>();
  getAlert.mockImplementation(() => (asked.resolve(), answer.promise));
  const reading = client.fetchQuery(alertLogsQuery(alert)).catch(() => 'cancelled');
  await asked.promise;
  client.clear();
  answer.resolve(alert);
  await reading;
  await Bun.sleep(1);
  expect(client.getQueryCache().getAll()).toEqual([]);
});

test('the alert that is read with its logs is kept otherwise', async () => {
  const client = new QueryClient();
  getAlert.mockResolvedValue(alert);
  await client.fetchQuery(alertLogsQuery(alert));
  expect(client.getQueryData(alertQuery('a').queryKey)).toEqual(alert);
});
