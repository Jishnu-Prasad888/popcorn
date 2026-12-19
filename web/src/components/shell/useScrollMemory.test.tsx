import { fireEvent, render, screen } from '@testing-library/react';
import { Link, MemoryRouter, useNavigate } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { useScrollMemory } from './useScrollMemory';

function Page() {
  useScrollMemory();
  const navigate = useNavigate();
  return (
    <>
      <Link to="/detail">open</Link>
      <button type="button" onClick={() => navigate(-1)}>
        back
      </button>
    </>
  );
}

const scrolled = (y: number) => {
  Object.defineProperty(window, 'scrollY', { configurable: true, value: y });
};

afterEach(() => {
  scrolled(0);
  vi.restoreAllMocks();
});

describe('useScrollMemory', () => {
  it('starts a new page at the top and returns to the old place on Back', () => {
    const scrollTo = vi
      .spyOn(window, 'scrollTo')
      .mockImplementation(((_: number, y: number) => scrolled(y)) as typeof window.scrollTo);
    render(
      <MemoryRouter>
        <Page />
      </MemoryRouter>,
    );
    scrolled(900);
    fireEvent.scroll(window);
    fireEvent.click(screen.getByRole('link', { name: 'open' }));
    expect(scrollTo).toHaveBeenLastCalledWith(0, 0);
    fireEvent.click(screen.getByRole('button', { name: 'back' }));
    expect(scrollTo).toHaveBeenLastCalledWith(0, 900);
  });
});
