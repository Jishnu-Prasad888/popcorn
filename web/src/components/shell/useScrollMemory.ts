/**
 * Scroll positions across navigation: a new page starts at the top, and Back
 * or Forward returns to where the person was. (Pages kept by the resource
 * cache render at once, so without this they would inherit each other's.)
 */
import { useLayoutEffect, useRef } from 'react';
import { useLocation, useNavigationType } from 'react-router-dom';

const positions = new Map<string, number>();

/** How long a restored page may take to grow tall enough. */
const RESTORE_MS = 3000;

export function useScrollMemory() {
  const { key, pathname } = useLocation();
  const type = useNavigationType();
  const lastPath = useRef(pathname);

  useLayoutEffect(() => {
    const samePath = lastPath.current === pathname;
    lastPath.current = pathname;
    const want = type === 'POP' ? (positions.get(key) ?? 0) : 0;
    let observer: ResizeObserver | undefined;
    let timer: number | undefined;
    const stop = () => {
      observer?.disconnect();
      window.clearTimeout(timer);
    };
    const reachable = () => document.documentElement.scrollHeight - window.innerHeight >= want;
    const go = () => {
      if (window.scrollY !== want) window.scrollTo(0, want);
    };
    // A filter change replaces the entry on the same page: stay put.
    if (type === 'POP' || (type === 'PUSH' && !samePath)) {
      go();
      if (want > 0 && !reachable() && typeof ResizeObserver !== 'undefined') {
        observer = new ResizeObserver(() => {
          if (!reachable()) return;
          go();
          stop();
        });
        observer.observe(document.body);
        timer = window.setTimeout(stop, RESTORE_MS);
      }
    }
    const save = () => positions.set(key, window.scrollY);
    // The person scrolling takes over from a pending restore.
    window.addEventListener('wheel', stop, { passive: true });
    window.addEventListener('touchstart', stop, { passive: true });
    window.addEventListener('scroll', save, { passive: true });
    return () => {
      stop();
      window.removeEventListener('wheel', stop);
      window.removeEventListener('touchstart', stop);
      window.removeEventListener('scroll', save);
    };
  }, [key, pathname, type]);
}
