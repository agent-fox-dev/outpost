import { Alert, AlertDescription } from '@/components/ui/alert';
import { Spinner } from '@/components/ui/spinner';
import { api, ApiError } from '../api';
import { APP_NAME } from '../brand';
import { Mark } from '../components/Icon';
import { useLoaded } from '../hooks/use-loaded';
import { Link } from '../router';

/** What POST /invites/{token}/accept answers. */
interface Accepted {
  team: { id: string; name: string };
  role: 'member' | 'admin';
}

/**
 * An invite's page: accepts the invite as the signed-in person. Without a
 * key the API answers 401, which sends the browser to sign in and back here.
 */
export function Invite({ token }: { token: string }) {
  const accepted = useLoaded(() =>
    api<Accepted>('POST', `/invites/${encodeURIComponent(token)}/accept`),
  );
  const failure =
    accepted.state === 'failed' &&
    !(accepted.error instanceof ApiError && accepted.error.status === 401)
      ? accepted.error instanceof Error
        ? accepted.error.message
        : String(accepted.error)
      : undefined;
  return (
    <main className="signin">
      <div className="signin-card">
        <Link to="/ui/tasks" aria-label={`${APP_NAME}, home`}>
          <Mark size={56} />
        </Link>
        <h1>{APP_NAME}</h1>
        <div className="signin-box">
          {accepted.state === 'loading' && <Spinner className="mx-auto" />}
          {accepted.state === 'ready' && (
            <>
              <p className="lead">
                You joined {accepted.data.team.name} as {accepted.data.role}
              </p>
              <p className="mt-2">
                <Link to="/ui/tasks">Go to the tasks</Link>
              </p>
            </>
          )}
          {failure && (
            <Alert variant="destructive">
              <AlertDescription>{failure}</AlertDescription>
            </Alert>
          )}
        </div>
      </div>
    </main>
  );
}
