import createClient from 'openapi-fetch';
import { asRecord, BadRequestError, EndpointUnavailableError, nonEmptyString } from '../api';
import type { components, paths } from './schema';

export type Schemas = components['schemas'];

const origin = () => (typeof location === 'undefined' ? 'http://localhost' : location.origin);

export const API_BASE = `${import.meta.env.VITE_API_URL || origin()}/api/v2`;

export const v2 = createClient<paths>({
  baseUrl: API_BASE,
  // Looked up for every request, so that tests can replace it.
  fetch: (request) => globalThis.fetch(request),
});

/** An error answer of the API v2, or of a proxy before it. */
export class ProblemError extends Error {
  readonly status: number;
  /** As in the specification, for example database_unavailable; undefined when a proxy answered. */
  readonly code?: string;
  readonly choices: string[];
  /** The policy that has the priority already, with priority_taken. */
  readonly policy?: string;
  /** The pause or stop that is there now, with brake_differs. */
  readonly brake?: Schemas['Brake'];

  constructor(message: string, status: number, code?: string, choices: string[] = [], policy?: string, brake?: Schemas['Brake']) {
    super(message);
    this.name = 'ProblemError';
    this.status = status;
    this.code = code;
    this.choices = choices;
    this.policy = policy;
    this.brake = brake;
  }
}

export const isProblem = (error: unknown, code: string): error is ProblemError => error instanceof ProblemError && error.code === code;

/** Errors that the same request gets again. */
export const isFinal = (error: unknown) =>
  error instanceof EndpointUnavailableError || error instanceof BadRequestError || (error instanceof ProblemError && (error.status < 500 || error.status === 501));

const NEEDS_SETUP = ['database_required', 'encryption_key_required', 'agents_required'];

/** The server knows the endpoint only by name, or not at all. */
export const isUnavailable = (error: unknown) =>
  error instanceof EndpointUnavailableError || (error instanceof ProblemError && error.status === 501 && !NEEDS_SETUP.includes(error.code ?? ''));

export const isMissing = (error: unknown) => error instanceof ProblemError && error.status === 404;

/** Somebody else changed or deleted it since it was read. */
export const isOutdated = (error: unknown) => isMissing(error) || (error instanceof ProblemError && (error.status === 412 || error.code === 'revision_mismatch'));

/** The ETag of a policy or an override, whose number is its revision. */
export const etagOf = ({ revision }: { revision: number }) => `"${revision}"`;

export const retryUnlessFinal = (failures: number, error: unknown) => !isFinal(error) && failures < 2;

function brakeOf(value: unknown): Schemas['Brake'] | undefined {
  const { id, level, by } = asRecord(value);
  return nonEmptyString(id) && nonEmptyString(level) && nonEmptyString(asRecord(by).kind) ? (value as Schemas['Brake']) : undefined;
}

function problemOf(status: number, body: unknown): Error {
  const raw = asRecord(body);
  const code = nonEmptyString(raw.code);
  const detail = nonEmptyString(raw.detail);
  // Without a problem document nobody knows the path: the server is too old for the API v2.
  if (status === 404 && !code) return new EndpointUnavailableError();
  if (!code) return new ProblemError(status === 502 || status === 503 || status === 504 ? `The Sartor server can't be reached (status ${status})` : `The request failed with status ${status}`, status);
  const choices = Array.isArray(raw.choices) ? raw.choices.filter((c): c is string => typeof c === 'string') : [];
  if (status === 400 && choices.length === 0 && code !== 'several_credentials') return new BadRequestError(detail);
  return new ProblemError(detail ?? nonEmptyString(raw.title) ?? `The request failed with status ${status}`, status, code, choices, nonEmptyString(raw.policy), brakeOf(raw.brake));
}

type Result<T> = { data?: T; error?: unknown; response: Response };

async function settle<T>(request: Promise<Result<T>>): Promise<Result<T>> {
  let result;
  try {
    result = await request;
  } catch (error) {
    // Not JSON, although the status says that all is well: another server answers here.
    if (error instanceof SyntaxError) throw new ProblemError('The answer is not one of the Sartor API', 0);
    throw new ProblemError("The Sartor server can't be reached", 0);
  }
  if (!result.response.ok) throw problemOf(result.response.status, result.error);
  return result;
}

/** The answer of a request, or an error with the server's message. */
export async function unwrap<T>(request: Promise<Result<T>>): Promise<T> {
  const { data, response } = await settle(request);
  if (!data || typeof data !== 'object') throw new ProblemError('The server sent an empty answer', response.status);
  return data;
}

/** For requests that are answered without content. */
export async function done(request: Promise<Result<unknown>>): Promise<void> {
  await settle(request);
}
