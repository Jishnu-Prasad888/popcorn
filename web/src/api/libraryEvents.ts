/**
 * "The library changed on disk."
 *
 * Files can appear, move or vanish outside Popcorn (a file manager, a sync
 * tool); the server notices on its next rescan. When the app learns of that —
 * the index counts moved, or the tab came back to the front — it announces it
 * here, and any open list quietly re-reads itself. Nothing flashes and no
 * scroll position is lost: pages keep showing what they have until the fresh
 * result arrives.
 */

import { useEffect, useState } from 'react';

const EVENT = 'popcorn:library-changed';

export function notifyLibraryChanged(libraryId: string) {
  window.dispatchEvent(new CustomEvent(EVENT, { detail: { libraryId } }));
}

/** A counter that ticks each time `libraryId` is announced as changed. */
export function useLibraryChangeTick(libraryId: string | null): number {
  const [tick, setTick] = useState(0);
  useEffect(() => {
    if (!libraryId) return;
    const onChange = (e: Event) => {
      const id = (e as CustomEvent<{ libraryId: string }>).detail?.libraryId;
      if (id === libraryId) setTick((n) => n + 1);
    };
    window.addEventListener(EVENT, onChange);
    return () => window.removeEventListener(EVENT, onChange);
  }, [libraryId]);
  return tick;
}

/** A counter that ticks when any of `libraryIds` is announced as changed. */
export function useLibrariesChangeTick(libraryIds: readonly string[]): number {
  // A stable string identity for the set, so an inline array does not
  // re-subscribe on every render.
  const key = libraryIds.join(',');
  const [tick, setTick] = useState(0);
  useEffect(() => {
    if (!key) return;
    const ids = new Set(key.split(','));
    const onChange = (e: Event) => {
      const id = (e as CustomEvent<{ libraryId: string }>).detail?.libraryId;
      if (ids.has(id)) setTick((n) => n + 1);
    };
    window.addEventListener(EVENT, onChange);
    return () => window.removeEventListener(EVENT, onChange);
  }, [key]);
  return tick;
}

/** A counter that ticks when any library changes, while `enabled`. */
export function useAnyLibraryChangeTick(enabled: boolean): number {
  const [tick, setTick] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    const onChange = () => setTick((n) => n + 1);
    window.addEventListener(EVENT, onChange);
    return () => window.removeEventListener(EVENT, onChange);
  }, [enabled]);
  return tick;
}
