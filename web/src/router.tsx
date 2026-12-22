import { useEffect, useState, type ComponentProps, type ReactNode } from 'react';

/** Where the website is: the path and the query string of the page. */
export interface Location {
  path: string;
  /** The query string, with its leading '?' when it has one. */
  search: string;
}

function currentLocation(): Location {
  return { path: window.location.pathname, search: window.location.search };
}

/** The current location of the page, following history navigation. */
export function useLocation(): Location {
  const [location, setLocation] = useState(currentLocation);
  useEffect(() => {
    const onPop = () =>
      setLocation((before) => {
        const now = currentLocation();
        return now.path === before.path && now.search === before.search ? before : now;
      });
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, []);
  return location;
}

/**
 * Moves to `path` (with its query string) within the website without a
 * reload; `replace` replaces the current history entry instead of adding one.
 */
export function navigate(path: string, { replace = false } = {}): void {
  if (replace) window.history.replaceState(null, '', path);
  else window.history.pushState(null, '', path);
  window.dispatchEvent(new PopStateEvent('popstate'));
  window.scrollTo(0, 0);
}

/**
 * A link within the website, followed without a reload. It takes an anchor's
 * other properties too, so that it can be an item of a menu.
 */
export function Link({
  to,
  children,
  current = false,
  onClick,
  ...anchor
}: Omit<ComponentProps<'a'>, 'href'> & {
  to: string;
  children: ReactNode;
  /** Marks the link as the page being shown. */
  current?: boolean;
}) {
  return (
    <a
      {...anchor}
      href={to}
      aria-current={current ? 'page' : undefined}
      onClick={(e) => {
        onClick?.(e);
        if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
        e.preventDefault();
        navigate(to);
      }}
    >
      {children}
    </a>
  );
}
