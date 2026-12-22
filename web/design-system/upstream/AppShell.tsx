import { useRef, type ReactNode } from 'react';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { getMe } from '../api';
import { APP_NAME } from '../brand';
import { useLoaded } from '../hooks/use-loaded';
import { Link, navigate, type Location } from '../router';
import { Icon, Mark, type IconName } from './Icon';

/** One tab of the header. */
export interface Section {
  to: string;
  label: string;
  icon: IconName;
}

/** The first letters of a name, for the account button. */
function initials(name: string): string {
  const words = name.trim().split(/\s+/);
  return (
    (words[0]?.[0] ?? '') + (words.length > 1 ? (words.at(-1)?.[0] ?? '') : '')
  ).toUpperCase();
}

/** The account menu: who is signed in, the way to the settings, and signing out. */
function AccountMenu() {
  const me = useLoaded(getMe);
  const signOut = useRef<HTMLFormElement>(null);
  const user = me.state === 'ready' ? me.data : null;
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            variant="outline"
            size="icon"
            className="rounded-full"
            aria-label="Account"
            title="Account"
          >
            {user ? <span className="text-xs">{initials(user.name)}</span> : <Icon name="more" />}
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="min-w-52">
          {user && (
            <>
              <DropdownMenuLabel>
                <div>{user.name}</div>
                <div className="muted text-xs font-normal">{user.email}</div>
              </DropdownMenuLabel>
              <DropdownMenuSeparator />
            </>
          )}
          <DropdownMenuItem onSelect={() => navigate('/settings')}>
            <Icon name="settings" />
            Settings
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => signOut.current?.requestSubmit()}>
            <Icon name="signout" />
            Sign out
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      {/* Signing out is a POST, so that no link or image on another site can do it. */}
      <form ref={signOut} method="post" action="/auth/signout" hidden />
    </>
  );
}

/**
 * The frame of every signed-in page: the header (on one line, the mark, a tab
 * per section and the account menu) above the page. `actions` are shown before
 * the account menu: a search box, a "New" button.
 */
export function AppShell({
  sections,
  location,
  actions,
  children,
}: {
  sections: Section[];
  location: Location;
  actions?: ReactNode;
  children: ReactNode;
}) {
  const current = sections.find(
    (s) => location.path === s.to || location.path.startsWith(`${s.to}/`),
  );
  return (
    <div className="shell">
      <header className="site-header">
        <Link to={sections[0]?.to ?? '/'} className="brand" aria-label={APP_NAME} title={APP_NAME}>
          <Mark size={28} />
        </Link>
        <nav className="site-nav" aria-label="Sections">
          {sections.map((s) => (
            <Link
              key={s.to}
              to={s.to}
              className="site-nav-item"
              title={s.label}
              current={s === current}
            >
              <Icon name={s.icon} />
              <span className="site-nav-label">{s.label}</span>
            </Link>
          ))}
        </nav>
        <div className="site-header-actions">
          {actions}
          <AccountMenu />
        </div>
      </header>
      <main className="page" tabIndex={-1}>
        {children}
      </main>
    </div>
  );
}
