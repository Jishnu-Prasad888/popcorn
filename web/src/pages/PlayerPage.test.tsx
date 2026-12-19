import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { nextInDirection } from '../lib/spatialFocus';
import PlayerPage from './PlayerPage';

const originalFetch = globalThis.fetch;

interface Options {
  method?: 'direct' | 'remux' | 'transcode';
  busy?: boolean;
  /** The server offers HLS; `from` is the earliest it still has. */
  hls?: { from: number };
}

function json(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const info = {
  item: { id: 'm1', type: 'movie', library_id: 'l', title: 'Heat', duration_secs: 6000 },
  files: [{ id: 'f1', name: 'heat.mkv', duration_secs: 6000, streams: [] }],
  file_id: 'f1',
  subtitles: [],
  audio: 0,
  subtitle: '',
  resume_secs: 0,
  markers: {},
  next: { id: 'm2', type: 'movie', library_id: 'l', title: 'Next' },
  previous: null,
  preferences: {
    autoplay_next: true,
    skip_forward: 30,
    skip_backward: 10,
    skip_intro: 'off',
    skip_credits: 'off',
    subtitle_style: { size: 100, position: 6, color: '#fff', background: 'none', opacity: 50 },
  },
  ffmpeg: true,
};

function mockServer({ method = 'direct', busy = false, hls }: Options = {}) {
  const progress: { position_secs: number; ended: boolean }[] = [];
  const decided: string[] = [];
  globalThis.fetch = vi.fn(async (input: URL | RequestInfo, init?: RequestInit) => {
    const url = new URL(String(input), 'http://x');
    if (url.pathname.includes('/play/movie/')) return json(info);
    if (url.pathname.endsWith('/decide')) {
      const forced = url.searchParams.get('method');
      decided.push(forced ?? '');
      if (busy && forced)
        return json({ error: { code: 'SERVICE_UNAVAILABLE', message: 'Server is busy.' } }, 503);
      const m = forced ?? method;
      return json({
        decision: { method: m, video_copy: false, audio_copy: false, reasons: [] },
        url: m === 'direct' ? '/file' : `/stream?method=${m}`,
        ...(hls && m !== 'direct' ? { hls_url: `/hls.m3u8?method=${m}` } : {}),
      });
    }
    if (url.pathname.endsWith('/hls-status')) return json({ ...hls, to: 6000, done: false });
    if (url.pathname.endsWith('/playback/progress')) {
      progress.push(JSON.parse(String(init?.body)));
      return json({});
    }
    return new Response(null, { status: 204 });
  }) as typeof fetch;
  return { progress, decided };
}

async function renderPlayer() {
  const view = render(
    <MemoryRouter initialEntries={['/play/l/movie/m1']}>
      <Routes>
        <Route path="/play/:lib/:type/:id" element={<PlayerPage />} />
      </Routes>
    </MemoryRouter>,
  );
  const video = await waitFor(() => {
    const v = view.container.querySelector('video');
    expect(v).not.toBeNull();
    return v!;
  });
  return { ...view, video };
}

/** jsdom plays nothing: give the element a clock and a paused state. */
function drive(video: HTMLVideoElement) {
  const state = { time: 0, paused: false };
  Object.defineProperty(video, 'currentTime', {
    configurable: true,
    get: () => state.time,
    set: (t: number) => (state.time = t),
  });
  Object.defineProperty(video, 'paused', { configurable: true, get: () => state.paused });
  Object.defineProperty(video, 'buffered', {
    configurable: true,
    get: () => ({ length: 0, start: () => 0, end: () => 0 }),
  });
  return state;
}

const lastSrc = (c: HTMLElement) => c.querySelector('video')?.getAttribute('src') ?? '';

beforeEach(() => {
  vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
  vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => undefined);
});

afterEach(() => {
  globalThis.fetch = originalFetch;
  vi.restoreAllMocks();
});

describe('player streams', () => {
  it('resumes a converted stream that stops short instead of marking it watched', async () => {
    const server = mockServer({ method: 'transcode' });
    const { container, video } = await renderPlayer();
    const state = drive(video);
    state.time = 900;
    fireEvent.ended(video);
    await waitFor(() => expect(lastSrc(container)).toContain('start=900.000'));
    expect(server.progress.some((p) => p.ended)).toBe(false);
    expect(server.progress.at(-1)?.position_secs).toBe(900);
  });

  it('saves the real position, not the stream start, when leaving', async () => {
    const server = mockServer({ method: 'transcode' });
    const { video, unmount } = await renderPlayer();
    drive(video).time = 1234;
    fireEvent.timeUpdate(video);
    server.progress.length = 0;
    unmount();
    expect(server.progress.at(-1)?.position_secs).toBe(1234);
  });

  it('falls back from the original to a remux and then a transcode', async () => {
    const server = mockServer();
    const { container, video } = await renderPlayer();
    drive(video);
    fireEvent.error(video);
    await waitFor(() => expect(lastSrc(container)).toContain('method=remux'));
    fireEvent.error(container.querySelector('video')!);
    await waitFor(() => expect(lastSrc(container)).toContain('method=transcode'));
    expect(server.decided).toEqual(['', 'remux', 'transcode']);
  });

  it('says the server is busy when it is', async () => {
    mockServer({ method: 'transcode', busy: true });
    const { video } = await renderPlayer();
    drive(video);
    fireEvent.error(video);
    expect(await screen.findByText('Server is busy.')).toBeInTheDocument();
  });
});

describe('player HLS', () => {
  const playsHLS = (vendor = 'Apple Computer, Inc.') => {
    vi.spyOn(navigator, 'vendor', 'get').mockReturnValue(vendor);
    vi.spyOn(HTMLMediaElement.prototype, 'canPlayType').mockImplementation((t) =>
      t === 'application/vnd.apple.mpegurl' ? 'maybe' : '',
    );
  };

  it('keeps the progressive stream outside Safari, even where HLS would open', async () => {
    playsHLS('Google Inc.');
    mockServer({ method: 'transcode', hls: { from: 0 } });
    const { container } = await renderPlayer();
    expect(lastSrc(container)).toContain('/stream?method=transcode');
  });

  it('goes over to the progressive stream when HLS will not load', async () => {
    playsHLS();
    mockServer({ method: 'transcode', hls: { from: 0 } });
    const { container, video } = await renderPlayer();
    expect(lastSrc(container)).toMatch(/^\/hls\.m3u8\?.*&n=1$/);
    drive(video);
    fireEvent.error(video);
    await waitFor(() => expect(lastSrc(container)).toMatch(/^\/stream\?method=transcode/));
  });

  it('starts a stream that broke again where it was', async () => {
    playsHLS();
    mockServer({ method: 'transcode', hls: { from: 0 } });
    const { container, video } = await renderPlayer();
    const state = drive(video);
    fireEvent.loadedMetadata(video);
    state.time = 900;
    fireEvent.timeUpdate(video);
    fireEvent.error(video);
    await waitFor(() => expect(lastSrc(container)).toContain('start=900.000'), { timeout: 3000 });
    expect(lastSrc(container)).toContain('/hls.m3u8');
  });

  it('seeks within what the server kept, and restarts before it', async () => {
    playsHLS();
    mockServer({ method: 'transcode', hls: { from: 100 } });
    const { container, video } = await renderPlayer();
    const state = drive(video);
    Object.defineProperty(video, 'seekable', {
      configurable: true,
      get: () => ({ length: 1, start: () => 0, end: () => 800 }),
    });
    fireEvent.loadedMetadata(video);
    state.time = 500;
    fireEvent.timeUpdate(video);
    const bar = screen.getByRole('slider', { name: 'Seek' });
    fireEvent.change(bar, { target: { value: '300' } });
    await waitFor(() => expect(state.time).toBe(300));
    fireEvent.seeked(video);
    fireEvent.change(bar, { target: { value: '50' } });
    await waitFor(() => expect(lastSrc(container)).toContain('start=50.000'));
  });
});

describe('player input', () => {
  it('keeps shortcuts working while a control has focus', async () => {
    mockServer();
    const { video } = await renderPlayer();
    const state = drive(video);
    state.time = 100;
    const settings = screen.getByRole('button', { name: 'Playback settings' });
    settings.focus();
    fireEvent.keyDown(settings, { key: 'ArrowRight' });
    expect(state.time).toBe(110);
  });

  it('moves between controls with the arrows after OK on a remote', async () => {
    mockServer();
    const { video } = await renderPlayer();
    const state = drive(video);
    state.time = 100;
    const play = screen.getByRole('button', { name: /^(Play|Pause)$/ });
    const back = screen.getByRole('button', { name: /^Back 10/ });
    const at = (el: Element, left: number) => {
      el.getBoundingClientRect = () =>
        ({ left, right: left + 40, top: 500, bottom: 540, width: 40, height: 40 }) as DOMRect;
    };
    at(play, 0);
    at(back, 60);
    fireEvent.keyDown(document.body, { key: 'Enter' });
    expect(play).toHaveFocus();
    fireEvent.keyDown(play, { key: 'ArrowRight' });
    expect(back).toHaveFocus();
    expect(state.time).toBe(100);
  });

  it('shows the controls on a first tap and skips on a double tap', async () => {
    mockServer();
    const { container, video } = await renderPlayer();
    const state = drive(video);
    state.time = 100;
    video.getBoundingClientRect = () => ({ left: 0, width: 900 }) as DOMRect;
    const tap = (x: number) => {
      fireEvent.pointerDown(video, { pointerType: 'touch' });
      fireEvent.click(video, { clientX: x });
    };
    vi.useFakeTimers();
    try {
      fireEvent.playing(video);
      fireEvent.play(video);
      fireEvent.mouseMove(container.querySelector('.player')!);
      act(() => void vi.advanceTimersByTime(4000));
      expect(container.querySelector('.player')).toHaveAttribute('data-idle', 'true');
      tap(450);
      expect(video.pause).not.toHaveBeenCalled();
      tap(800);
      tap(800);
      act(() => void vi.advanceTimersByTime(1000));
      expect(state.time).toBe(130);
      expect(video.pause).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it('uses the video’s own full screen where the page cannot have one', async () => {
    mockServer();
    const { video } = await renderPlayer();
    const enter = vi.fn();
    Object.assign(video, { webkitEnterFullscreen: enter });
    fireEvent.click(screen.getByRole('button', { name: 'Full screen' }));
    expect(enter).toHaveBeenCalled();
  });
});

describe('nextInDirection', () => {
  const box = (left: number, top: number, width = 40) => {
    const el = document.createElement('button');
    el.getBoundingClientRect = () =>
      ({ left, top, width, height: 40, right: left + width, bottom: top + 40 }) as DOMRect;
    return el;
  };

  it('prefers what is in line over what is nearer off to the side', () => {
    const from = box(0, 500);
    const seekBar = box(0, 440, 1000);
    const farAbove = box(0, 0);
    const beside = box(60, 500);
    const all = [from, seekBar, farAbove, beside];
    expect(nextInDirection(from, all, 'up')).toBe(seekBar);
    expect(nextInDirection(from, all, 'right')).toBe(beside);
    expect(nextInDirection(from, all, 'down')).toBeNull();
  });
});
