import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { describe, expect, it } from 'vitest';

import type { Card } from '../../api/media';
import { mockApi } from '../../test/harness';
import { ToastProvider } from '../ui/Toast';
import { CardGrid } from './Cards';

const movie: Card = {
  type: 'movie',
  id: 'm1',
  library_id: 'lib1',
  title: 'Heat',
  genres: [],
  added_at: '2026-01-01T00:00:00Z',
  art: { poster: true, backdrop: false, logo: false, thumb: false, version: 3 },
  available: true,
  season_number: 0,
};

function renderGrid() {
  mockApi();
  return render(
    <MemoryRouter>
      <ToastProvider>
        <CardGrid items={[movie]} />
      </ToastProvider>
    </MemoryRouter>,
  );
}

describe('poster cards', () => {
  it('offer narrower copies of the artwork', () => {
    const { container } = renderGrid();
    expect(container.querySelector('img')?.getAttribute('srcset')).toContain(
      '/art/movie/m1/poster?v=3&w=240 240w',
    );
  });

  it('open their menu from a button, for screens without a right-click', () => {
    renderGrid();
    expect(screen.queryByRole('menu')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Actions for Heat' }));
    expect(screen.getByRole('menuitem', { name: 'Mark watched' })).toBeInTheDocument();
  });
});
