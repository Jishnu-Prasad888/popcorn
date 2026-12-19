import { act, renderHook, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { notifyLibraryChanged } from './libraryEvents';
import { usePagedResource, useResource } from './resources';

describe('useResource', () => {
  it('keeps data on screen while a reload is under way', async () => {
    let n = 0;
    const { result } = renderHook(() => useResource(() => Promise.resolve(++n), []));
    await waitFor(() => expect(result.current.data).toBe(1));
    act(() => result.current.reload());
    expect(result.current.data).toBe(1);
    expect(result.current.loading).toBe(false);
    await waitFor(() => expect(result.current.data).toBe(2));
  });

  it('shows a cached result at once, then refreshes it, also after a library change', async () => {
    let n = 0;
    const useLoad = () => useResource(() => Promise.resolve(++n), [], true, 'test');
    const first = renderHook(useLoad);
    await waitFor(() => expect(first.result.current.data).toBe(1));
    first.unmount();

    const second = renderHook(useLoad);
    expect(second.result.current.data).toBe(1);
    expect(second.result.current.loading).toBe(false);
    await waitFor(() => expect(second.result.current.data).toBe(2));

    act(() => notifyLibraryChanged('lib1'));
    await waitFor(() => expect(second.result.current.data).toBe(3));
  });

  it('keeps a cached result when the server cannot be reached', async () => {
    const fn = vi
      .fn<() => Promise<number>>()
      .mockResolvedValueOnce(1)
      .mockRejectedValue(new TypeError('offline'));
    const { result } = renderHook(() => useResource(fn, [], true, 'offline'));
    await waitFor(() => expect(result.current.data).toBe(1));
    await act(async () => result.current.reload());
    expect(fn).toHaveBeenCalledTimes(2);
    expect(result.current.data).toBe(1);
    expect(result.current.error).toBeNull();
  });
});

describe('usePagedResource', () => {
  const all = Array.from({ length: 5 }, (_, i) => `item${i}`);
  const fetcher = () =>
    vi.fn((offset: number, limit: number) =>
      Promise.resolve({ items: all.slice(offset, offset + limit), total: all.length }),
    );

  it('asks for the next page only and appends it, and keeps it all for Back', async () => {
    const fetchPage = fetcher();
    const useList = () => usePagedResource(fetchPage, 'k', 2, (s) => s);
    const first = renderHook(useList);
    await waitFor(() => expect(first.result.current.items).toEqual(all.slice(0, 2)));
    act(() => first.result.current.loadMore());
    await waitFor(() => expect(first.result.current.items).toEqual(all.slice(0, 4)));
    expect(fetchPage.mock.calls).toEqual([
      [0, 2],
      [2, 2],
    ]);
    first.unmount();

    const second = renderHook(useList);
    expect(second.result.current.items).toEqual(all.slice(0, 4));
    await waitFor(() => expect(second.result.current.loading).toBe(false));
    expect(fetchPage.mock.calls[2]).toEqual([0, 4]);
  });
});
