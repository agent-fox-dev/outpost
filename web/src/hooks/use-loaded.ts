import { useEffect, useState } from 'react';

/** What a page knows of the data it asked for: still loading, loaded, or failed. */
export type Loaded<T> =
  { state: 'loading' } | { state: 'ready'; data: T } | { state: 'failed'; error: unknown };

/** Loads once when the component mounts, and says how far it got. */
export function useLoaded<T>(load: () => Promise<T>): Loaded<T> {
  const [loaded, setLoaded] = useState<Loaded<T>>({ state: 'loading' });
  useEffect(() => {
    let current = true;
    load().then(
      (data) => current && setLoaded({ state: 'ready', data }),
      (error: unknown) => current && setLoaded({ state: 'failed', error }),
    );
    return () => {
      current = false;
    };
    // `load` is read once, on mount.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  return loaded;
}
