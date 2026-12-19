/** Spatial focus movement for arrow keys and TV remotes. */

export type Direction = 'up' | 'down' | 'left' | 'right';

export const ARROW_DIRECTIONS: Record<string, Direction> = {
  ArrowUp: 'up',
  ArrowDown: 'down',
  ArrowLeft: 'left',
  ArrowRight: 'right',
};

/** The empty space between two spans on one axis, 0 when they overlap. */
const gap = (a0: number, a1: number, b0: number, b1: number) =>
  Math.max(0, Math.max(a0, b0) - Math.min(a1, b1));

/**
 * The element nearest to `from` in a direction: its centre must lie that way,
 * and being in line with `from` counts for more than being close.
 */
export function nextInDirection(
  from: Element,
  candidates: Iterable<HTMLElement>,
  dir: Direction,
): HTMLElement | null {
  const a = from.getBoundingClientRect();
  const horizontal = dir === 'left' || dir === 'right';
  const sign = dir === 'right' || dir === 'down' ? 1 : -1;
  let best: HTMLElement | null = null;
  let bestScore = Infinity;
  for (const el of candidates) {
    if (el === from) continue;
    const b = el.getBoundingClientRect();
    const dx = b.left + b.width / 2 - (a.left + a.width / 2);
    const dy = b.top + b.height / 2 - (a.top + a.height / 2);
    const along = sign * (horizontal ? dx : dy);
    if (along <= 1) continue;
    const across = horizontal
      ? gap(a.top, a.bottom, b.top, b.bottom)
      : gap(a.left, a.right, b.left, b.right);
    const score = along + 3 * across + 0.1 * Math.abs(horizontal ? dy : dx);
    if (score < bestScore) {
      best = el;
      bestScore = score;
    }
  }
  return best;
}
