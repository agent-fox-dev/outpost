import { useEffect, type ReactNode } from 'react';
import { Toaster } from '@/components/ui/sonner';
import { AppShell, type Section } from './components/AppShell';
import { ConfirmProvider } from './confirm';
import { Callback } from './pages/Callback';
import { Diff } from './pages/Diff';
import { Inbox } from './pages/Inbox';
import { Invite } from './pages/Invite';
import { ItemView, Items } from './pages/Items';
import { SignIn } from './pages/SignIn';
import {
  AccountSettings,
  AuditLog,
  TeamSettings,
  WorkspaceList,
  WorkspaceSettings,
} from './pages/Settings';
import { Tasks } from './pages/Tasks';
import { Terminal } from './pages/Terminal';
import { TaskView } from './pages/TaskView';
import { navigate, useLocation } from './router';

/**
 * The tabs of the signed-in pages. A page under a tab's path (/ui/tasks/3)
 * belongs to that tab.
 */
const SECTIONS: Section[] = [
  { to: '/ui/tasks', label: 'Tasks', icon: 'list' },
  { to: '/ui/items', label: 'Items', icon: 'box' },
  { to: '/ui/inbox', label: 'Needs you', icon: 'inbox' },
  { to: '/ui/settings', label: 'Settings', icon: 'settings' },
];

/** A page of the signed-in frame, by the parameters of its path and the page's query. */
type Page = (params: Record<string, string>, search: string) => ReactNode;

/** What a section shows until it has a page of its own. */
function Blank({ title }: { title: string }) {
  return (
    <div className="blankslate">
      <h1>{title}</h1>
      <p className="muted">Nothing here yet.</p>
    </div>
  );
}

/**
 * The signed-in pages, by path pattern: a segment ':name' matches any one
 * segment and gives its value as the parameter name.
 */
const ROUTES: [string, Page][] = [
  ['/ui/tasks', (_, search) => <Tasks search={search} />],
  ['/ui/tasks/:n', (p) => <TaskView key={p.n} n={Number(p.n)} />],
  ['/ui/tasks/:n/diff', (p) => <Diff key={p.n} n={Number(p.n)} />],
  ['/ui/tasks/:n/terminal', (p) => <Terminal key={p.n} n={Number(p.n)} />],
  ['/ui/items', (_, search) => <Items search={search} />],
  ['/ui/items/:n', (p) => <ItemView key={p.n} n={Number(p.n)} />],
  ['/ui/inbox', () => <Inbox />],
  ['/ui/settings', () => <AccountSettings />],
  ['/ui/settings/workspaces', () => <WorkspaceList />],
  ['/ui/settings/workspaces/:name', (p) => <WorkspaceSettings key={p.name} name={p.name ?? ''} />],
  ['/ui/settings/team', () => <TeamSettings />],
  ['/ui/settings/audit', () => <AuditLog />],
];

/** The parameters of path under pattern, or undefined when it does not match. */
function match(pattern: string, path: string): Record<string, string> | undefined {
  const want = pattern.split('/');
  const got = path.replace(/\/$/, '').split('/');
  if (want.length !== got.length) return undefined;
  const params: Record<string, string> = {};
  for (const [i, part] of want.entries()) {
    const value = got[i] as string;
    if (part.startsWith(':')) {
      try {
        params[part.slice(1)] = decodeURIComponent(value);
      } catch {
        // Not a parameter any page holds: the page is not found.
        return undefined;
      }
    } else if (part !== value) return undefined;
  }
  return params;
}

/**
 * The UI: one page per path under /ui/. The sign-in pages and an invite's
 * page stand on their own; every other page is inside the signed-in frame.
 */
export function App() {
  const location = useLocation();
  const { path } = location;
  const home = path === '/ui' || path === '/ui/';
  // /ui/ itself shows the tasks, in place of itself. The effect runs after
  // useLocation's, which listens for the move.
  useEffect(() => {
    if (home) navigate('/ui/tasks', { replace: true });
  }, [home]);
  if (home) return null;
  if (path === '/ui/signin') return <SignIn />;
  if (path === '/ui/callback') return <Callback />;
  const invite = match('/ui/invite/:token', path);
  if (invite) return <Invite key={invite.token} token={invite.token as string} />;
  let page: ReactNode = <Blank title="Not found" />;
  for (const [pattern, render] of ROUTES) {
    const params = match(pattern, path);
    if (params) {
      page = render(params, location.search);
      break;
    }
  }
  return (
    <ConfirmProvider>
      <AppShell sections={SECTIONS} location={location}>
        {page}
      </AppShell>
      <Toaster position="bottom-center" />
    </ConfirmProvider>
  );
}
