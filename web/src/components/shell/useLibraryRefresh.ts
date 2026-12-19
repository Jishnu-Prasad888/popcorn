/**
 * Keeps open lists current after scans the app cannot see happen: they are
 * fetched again when the tab comes back, and now and then while it is shown.
 */
import { useEffect } from 'react';

import { notifyLibraryChanged } from '../../api/libraryEvents';

export const REFRESH_MS = 5 * 60 * 1000;
/** A glance away shorter than this is not worth a round of requests. */
const AWAY_MS = 10 * 1000;

export function useLibraryRefresh(libraryIds: readonly string[]) {
  const ids = libraryIds.join(',');
  useEffect(() => {
    if (!ids) return;
    const announce = () => ids.split(',').forEach(notifyLibraryChanged);
    let hiddenAt: number | null = null;
    const onVisibility = () => {
      if (document.hidden) hiddenAt = Date.now();
      else if (hiddenAt !== null && Date.now() - hiddenAt >= AWAY_MS) announce();
    };
    const timer = window.setInterval(() => {
      if (!document.hidden) announce();
    }, REFRESH_MS);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [ids]);
}
