import { describe, expect, it } from 'vitest';

import { pickNext } from './spatialNav';

const box = (col: number, row: number) => ({
  left: col * 110,
  right: col * 110 + 100,
  top: row * 160,
  bottom: row * 160 + 150,
});

describe('pickNext', () => {
  // Two full rows of three, and one card on the third.
  const grid = [box(0, 0), box(1, 0), box(2, 0), box(0, 1), box(1, 1), box(2, 1), box(0, 2)];
  const move = (from: number, dir: Parameters<typeof pickNext>[2]) => {
    const rest = grid.filter((_, i) => i !== from);
    const next = rest[pickNext(grid[from]!, rest, dir)];
    return next ? grid.indexOf(next) : -1;
  };

  it('moves along a row and stops at its end', () => {
    expect(move(0, 'right')).toBe(1);
    expect(move(2, 'right')).toBe(-1);
    expect(move(4, 'left')).toBe(3);
  });

  it('moves to the nearest line in the same column', () => {
    expect(move(1, 'down')).toBe(4);
    expect(move(4, 'up')).toBe(1);
    expect(move(5, 'down')).toBe(6);
    expect(move(1, 'up')).toBe(-1);
  });
});
