/**
 * Arrow-key focus movement between cards, rows, buttons and the sidebar, for
 * TV remotes, which have no Tab key and no pointer.
 */
import { useEffect } from 'react';

export type Direction = 'left' | 'right' | 'up' | 'down';

export interface Box {
  left: number;
  right: number;
  top: number;
  bottom: number;
}

/**
 * The index of the box to move to from `from`, or -1. Left and right stay on
 * the same line; up and down take the nearest line, then the closest column.
 */
export function pickNext(from: Box, boxes: Box[], dir: Direction): number {
  const horizontal = dir === 'left' || dir === 'right';
  const sign = dir === 'right' || dir === 'down' ? 1 : -1;
  const main = (b: Box) => (horizontal ? (b.left + b.right) / 2 : (b.top + b.bottom) / 2);
  let best = -1;
  let bestScore = Infinity;
  boxes.forEach((b, i) => {
    const ahead = (main(b) - main(from)) * sign;
    if (ahead <= 1) return;
    let score: number;
    if (horizontal) {
      if (b.bottom <= from.top || b.top >= from.bottom) return;
      score = ahead;
    } else {
      // Past the whole edge, so neighbours on the same line do not count.
      const gap = sign > 0 ? b.top - from.bottom : from.top - b.bottom;
      if (gap < -1) return;
      const aside = Math.max(0, b.left - from.right, from.left - b.right);
      const offCentre = Math.abs((b.left + b.right) / 2 - (from.left + from.right) / 2);
      score = Math.max(0, gap) * 10 + aside * 3 + offCentre;
    }
    if (score < bestScore) {
      best = i;
      bestScore = score;
    }
  });
  return best;
}

const KEYS: Record<string, Direction> = {
  ArrowLeft: 'left',
  ArrowRight: 'right',
  ArrowUp: 'up',
  ArrowDown: 'down',
};

const FOCUSABLE = 'a[href], button:not(:disabled), [tabindex]:not([tabindex="-1"])';
/** Places where arrow keys already mean something. */
const OWN_ARROWS =
  'input, textarea, select, video, [contenteditable="true"], [role="menu"], [role="dialog"], [role="slider"]';

function targets(): HTMLElement[] {
  return [...document.querySelectorAll<HTMLElement>(FOCUSABLE)].filter((el) => {
    if (el.closest('[data-nav-skip], [inert], [aria-hidden="true"]')) return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== 'hidden';
  });
}

function onKeyDown(e: KeyboardEvent) {
  const dir = KEYS[e.key];
  if (!dir || e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
  const active = document.activeElement as HTMLElement | null;
  let next: HTMLElement | undefined;
  if (!active || active === document.body) {
    // Up and down still scroll; left or right steps onto the first card.
    if (dir === 'up' || dir === 'down') return;
    next = targets().find((el) => {
      const r = el.getBoundingClientRect();
      return el.closest('main') !== null && r.bottom > 0 && r.top < window.innerHeight;
    });
  } else {
    if (active.closest(OWN_ARROWS)) return;
    const all = targets().filter((el) => el !== active);
    const from = active.getBoundingClientRect();
    const boxes = all.map((el) => el.getBoundingClientRect());
    next = all[pickNext(from, boxes, dir)];
  }
  if (!next) return; // nothing that way: let the page scroll
  e.preventDefault();
  next.focus({ preventScroll: true });
  next.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
}

export function useSpatialNavigation() {
  useEffect(() => {
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);
}
