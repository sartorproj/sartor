import { shellWord } from './agent';

export interface ApiRequest {
  method: 'PUT' | 'POST' | 'DELETE';
  /** Below /api/v2, already encoded. */
  path: string;
  /** Of what the request changes. */
  etag?: string;
  /** Refused when it is there already. */
  create?: boolean;
  body?: unknown;
}

/** The request as a command. The key stays in a variable, so that it isn't in the history of the shell. */
export function curl({ method, path, etag, create, body }: ApiRequest): string {
  return [
    `curl -X ${method} "$SARTOR_URL"${shellWord(`/api/v2${path}`)}`,
    '-H "X-API-Key: $SARTOR_API_KEY"',
    etag && `-H ${shellWord(`If-Match: ${etag}`)}`,
    create && "-H 'If-None-Match: *'",
    body !== undefined && "-H 'Content-Type: application/json'",
    body !== undefined && `-d ${shellWord(JSON.stringify(body, null, 2))}`,
  ]
    .filter(Boolean)
    .join(' \\\n  ');
}
