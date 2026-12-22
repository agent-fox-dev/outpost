import { Alert, AlertDescription } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { Spinner } from '@/components/ui/spinner';
import { api } from '../api';
import { APP_NAME, APP_TAGLINE } from '../brand';
import { Mark } from '../components/Icon';
import { useLoaded } from '../hooks/use-loaded';
import { Link } from '../router';

/** A sign-in provider the server offers, as GET /auth/providers lists it. */
interface Provider {
  name: string;
  authorize_url: string;
}

/** Where the state of a sign-in in progress, and its provider, are kept. */
const STATE = 'outpost.state';
const PROVIDER = 'outpost.provider';

/** A sign-in's state: 16 random bytes, in hex. */
function newState(): string {
  const bytes = new Uint8Array(16);
  window.crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Sends the browser to the provider, which sends it back to /ui/callback. */
function start(provider: Provider) {
  const state = newState();
  window.sessionStorage.setItem(STATE, state);
  window.sessionStorage.setItem(PROVIDER, provider.name);
  const url = new URL(provider.authorize_url);
  url.searchParams.set('redirect_uri', `${window.location.origin}/ui/callback`);
  url.searchParams.set('state', state);
  window.location.assign(url.toString());
}

/** The sign-in page: a button per provider the server offers. */
export function SignIn() {
  const providers = useLoaded(() => api<Provider[]>('GET', '/auth/providers'));
  return (
    <main className="signin">
      <div className="signin-card">
        <Link to="/ui/tasks" className="brand" aria-label={`${APP_NAME}, home`}>
          <Mark size={56} />
        </Link>
        <h1>{APP_NAME}</h1>
        <p className="lead">{APP_TAGLINE}</p>
        <div className="signin-box">
          {providers.state === 'loading' && <Spinner className="mx-auto" />}
          {providers.state === 'ready' &&
            providers.data.map((p, i) => (
              <Button
                key={p.name}
                size="lg"
                variant={i === 0 ? 'default' : 'outline'}
                className={i === 0 ? 'w-full' : 'mt-2 w-full'}
                onClick={() => start(p)}
              >
                Sign in with {p.name}
              </Button>
            ))}
          {providers.state === 'ready' && providers.data.length === 0 && (
            <Alert>
              <AlertDescription>No sign-in provider is configured on this server.</AlertDescription>
            </Alert>
          )}
          {providers.state === 'failed' && (
            <Alert variant="destructive">
              <AlertDescription>
                The sign-in providers could not be loaded: {String(providers.error)}
              </AlertDescription>
            </Alert>
          )}
        </div>
      </div>
    </main>
  );
}
