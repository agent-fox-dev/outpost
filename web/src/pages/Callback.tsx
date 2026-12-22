import { useEffect, useState } from 'react';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { Spinner } from '@/components/ui/spinner';
import { api, ApiError } from '../api';
import { APP_NAME } from '../brand';
import { Mark } from '../components/Icon';
import { Link, navigate } from '../router';

/** What POST /auth/callback answers. */
interface SignedIn {
  api_key: { key: string };
}

/** How long, in days, the API key a sign-in makes lasts. */
const KEY_DAYS = 30;

/**
 * Takes the provider's answer: checks the state the sign-in kept (once:
 * reading it removes it), exchanges the code for an API key, keeps the key
 * and returns to the page the sign-in started from.
 */
async function finish(): Promise<void> {
  const params = new URLSearchParams(window.location.search);
  const kept = window.sessionStorage.getItem('outpost.state');
  const provider = window.sessionStorage.getItem('outpost.provider') ?? '';
  window.sessionStorage.removeItem('outpost.state');
  window.sessionStorage.removeItem('outpost.provider');
  const state = params.get('state');
  if (!kept || !state || state !== kept) throw new Error('sign-in failed: state mismatch');
  const error = params.get('error');
  if (error) throw new Error(`sign-in failed: ${error}`);
  const code = params.get('code');
  if (!code) throw new Error('sign-in failed: the provider sent no code');
  const answer = await api<SignedIn>('POST', '/auth/callback', {
    provider,
    code,
    redirect_uri: `${window.location.origin}/ui/callback`,
    expires: KEY_DAYS,
  });
  window.localStorage.setItem('outpost.key', answer.api_key.key);
  const back = window.sessionStorage.getItem('outpost.returnTo');
  window.sessionStorage.removeItem('outpost.returnTo');
  navigate(back?.startsWith('/ui/') ? back : '/ui/tasks', { replace: true });
}

/** The page the provider sends the browser back to. */
export function Callback() {
  const [failure, setFailure] = useState<string>();
  useEffect(() => {
    finish().catch((e: unknown) =>
      setFailure(
        e instanceof ApiError
          ? `sign-in failed: ${e.message}`
          : e instanceof Error
            ? e.message
            : String(e),
      ),
    );
  }, []);
  return (
    <main className="signin">
      <div className="signin-card">
        <Link to="/ui/signin" aria-label={`${APP_NAME}, sign in`}>
          <Mark size={56} />
        </Link>
        <h1>{APP_NAME}</h1>
        <div className="signin-box">
          {failure ? (
            <>
              <Alert variant="destructive">
                <AlertDescription>{failure}</AlertDescription>
              </Alert>
              <p className="mt-2">
                <Link to="/ui/signin">Sign in again</Link>
              </p>
            </>
          ) : (
            <Spinner className="mx-auto" />
          )}
        </div>
      </div>
    </main>
  );
}
