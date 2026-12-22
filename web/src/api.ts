/**
 * The UI's calls to Outpost's API under /api/v1. The API key the sign-in
 * gave is kept in localStorage and sent as a bearer token; a 401 means the
 * key is gone or expired, and sends the browser to the sign-in page.
 */
import { navigate } from './router';

/** Where the API key is kept. */
const KEY = 'outpost.key';

/** Where the page a sign-in was started from is kept, to return to. */
const RETURN_TO = 'outpost.returnTo';

/** The calls signing in makes, which carry no key. */
const SIGN_IN = new Set(['GET /auth/providers', 'POST /auth/callback']);

/** The pages a person is not sent back to after signing in. */
const PUBLIC = ['/ui/signin', '/ui/callback'];

/** The signed-in person, as the account menu shows them. */
export interface Me {
  name: string;
  email: string;
}

/** An answer of the API that is not a success: its status and its message. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

type Query = Record<string, string | number | boolean | undefined>;

/**
 * Calls the API: method and path relative to /api/v1, a JSON body, and the
 * query apart. Returns the parsed answer; throws ApiError on any other status.
 */
export async function api<T>(
  method: string,
  path: string,
  body?: unknown,
  query?: Query,
): Promise<T> {
  const headers = new Headers();
  const key = window.localStorage.getItem(KEY);
  const signingIn = SIGN_IN.has(`${method} ${path}`);
  if (key && !signingIn) headers.set('Authorization', `Bearer ${key}`);
  if (body !== undefined) headers.set('Content-Type', 'application/json');
  const params = new URLSearchParams();
  for (const [name, value] of Object.entries(query ?? {})) {
    if (value !== undefined) params.set(name, String(value));
  }
  const search = params.size > 0 ? `?${params.toString()}` : '';
  const response = await fetch(`/api/v1${path}${search}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 401 && !signingIn) {
    window.localStorage.removeItem(KEY);
    const here = window.location.pathname;
    if (!PUBLIC.includes(here)) {
      window.sessionStorage.setItem(RETURN_TO, here + window.location.search);
      navigate('/ui/signin');
    }
    throw new ApiError(401, 'signed out');
  }
  if (!response.ok) {
    const envelope = (await response.json().catch(() => ({}))) as { error?: { message?: string } };
    throw new ApiError(response.status, envelope.error?.message ?? response.statusText);
  }
  if (response.status === 204 || response.status === 304) return undefined as T;
  const text = await response.text();
  return (text === '' ? undefined : JSON.parse(text)) as T;
}

/** The signed-in person, from GET /user. */
export async function getMe(): Promise<Me> {
  const user = await api<{ username: string; email: string }>('GET', '/user');
  return { name: user.username, email: user.email };
}

/** Signs out: forgets the key and shows the sign-in page, sending nothing. */
export function signOut(): void {
  window.localStorage.removeItem(KEY);
  window.sessionStorage.removeItem(RETURN_TO);
  navigate('/ui/signin');
}
