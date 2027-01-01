import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Connect, Plugin } from 'vite';
import { handle } from './src/mocks/handle.ts';
import { isScenario, type ScenarioName } from './src/mocks/scenarios.ts';

const COOKIE = 'sartor-mock';

const scenarioOf = (request: IncomingMessage): ScenarioName => {
  const name = request.headers.cookie?.split('; ').find((c) => c.startsWith(`${COOKIE}=`))?.slice(COOKIE.length + 1);
  return isScenario(name) ? name : 'full';
};

async function bodyOf(request: IncomingMessage): Promise<unknown> {
  let text = '';
  for await (const chunk of request) text += chunk;
  try {
    return text ? JSON.parse(text) : undefined;
  } catch {
    return undefined;
  }
}

async function answer(request: IncomingMessage, response: ServerResponse) {
  // Tests set a time, so that their pictures are the same every day.
  const now = process.env.MOCK_NOW ? Date.parse(process.env.MOCK_NOW) : undefined;
  const result = handle({ method: request.method ?? 'GET', url: request.url ?? '/', body: await bodyOf(request) }, scenarioOf(request), now);
  response.statusCode = result.status;
  result.headers.forEach((value, name) => response.setHeader(name, value));
  response.end(await result.text());
}

/** Answers `/api` with invented data. `?mock=<scenario>` in the address of a page picks another state. */
export function mockServer(): Plugin {
  const middleware: Connect.NextHandleFunction = (request, response, next) => {
    if (request.url?.startsWith('/api/')) {
      answer(request, response).catch(next);
      return;
    }
    const name = new URL(request.url ?? '/', 'http://mock').searchParams.get('mock');
    if (isScenario(name)) response.setHeader('set-cookie', `${COOKIE}=${name}; Path=/; SameSite=Lax`);
    next();
  };
  return {
    name: 'sartor-mock-server',
    configureServer: (server) => void server.middlewares.use(middleware),
    configurePreviewServer: (server) => void server.middlewares.use(middleware),
  };
}
