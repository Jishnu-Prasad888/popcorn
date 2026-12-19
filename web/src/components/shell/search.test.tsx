import { fireEvent, screen, waitFor } from '@testing-library/react';
import { Link, Route, Routes } from 'react-router-dom';
import { describe, expect, it } from 'vitest';

import { renderPage } from '../../test/harness';
import { SearchBar } from './SearchBar';

function Page() {
  return (
    <>
      <SearchBar />
      <Link to="/search?q=Action">Action</Link>
      <Routes>
        <Route path="*" element={null} />
      </Routes>
    </>
  );
}

describe('SearchBar', () => {
  it('follows a link to a search instead of undoing it', async () => {
    renderPage(<Page />, { route: '/search', bare: true });
    const box = screen.getByRole('searchbox');
    fireEvent.click(screen.getByRole('link', { name: 'Action' }));
    await waitFor(() => expect(box).toHaveValue('Action'));
    // Past the typing delay, the box has not put its old text back.
    await new Promise((r) => setTimeout(r, 350));
    expect(box).toHaveValue('Action');
  });

  it('searches as you type from any page', async () => {
    renderPage(<Page />, { route: '/movies', bare: true });
    const box = screen.getByRole('searchbox');
    fireEvent.change(box, { target: { value: 'heat' } });
    await new Promise((r) => setTimeout(r, 350));
    expect(box).toHaveValue('heat');
  });
});
