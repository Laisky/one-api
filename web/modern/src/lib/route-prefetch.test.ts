import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { installRoutePrefetch, observeDrawerRoutePrefetch } from './route-prefetch';

const ASSETS = {
  '/models': ['Models.abcd.js', 'shared.1234.js'],
  '/tools': ['Tools.efgh.js', 'shared.1234.js'],
  '/status': ['Status.ijkl.js'],
};
let cleanup: (() => void) | undefined;
const fetchAsset = vi.fn();

describe('route asset prefetch', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(document, 'readyState', 'get').mockReturnValue('complete');
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true);
    fetchAsset.mockReset().mockResolvedValue(new Response('asset'));
    vi.stubGlobal('fetch', fetchAsset);
    document.body.innerHTML = `<script id="one-api-route-assets" type="application/json">${JSON.stringify(ASSETS)}</script>
      <a data-prefetch-route href="/models"><span>Models</span></a>
      <a data-prefetch-route href="/tools">Tools</a>
      <a data-prefetch-route href="/status">Status</a>
      <a data-prefetch-route href="/oauth/github">OAuth</a>
      <a data-prefetch-route href="/models?filter=private">Filtered models</a>
      <a data-prefetch-route href="/models" download>Download</a>
      <a href="/models">Unmarked link</a>`;
    cleanup = installRoutePrefetch();
  });

  afterEach(() => {
    cleanup?.();
    document.body.replaceChildren();
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  /** hover sends pointer intent from the matched element, defaulting to a mouse. */
  function hover(selector: string, type = 'pointerover', pointerType = 'mouse') {
    // MouseEvent preserves relatedTarget semantics in jsdom versions without PointerEvent.
    const event = new MouseEvent(type, { bubbles: true });
    Object.defineProperty(event, 'pointerType', { value: pointerType });
    document.querySelector(selector)!.dispatchEvent(event);
  }

  /** warmed returns the paths of speculative network requests made by the browser controller. */
  function warmed() {
    return fetchAsset.mock.calls.map(([url]) => (url as URL).pathname);
  }

  it('leaves first load and short pointer movements alone, then warms a held target', () => {
    vi.advanceTimersByTime(1000);
    expect(warmed()).toEqual([]);
    hover('a[href="/models"] span');
    vi.advanceTimersByTime(70);
    hover('a[href="/models"] span', 'pointerout');
    vi.advanceTimersByTime(200);
    expect(warmed()).toEqual([]);

    hover('a[href="/models"] span');
    vi.advanceTimersByTime(150);
    expect(warmed()).toEqual(['/Models.abcd.js', '/shared.1234.js']);
    expect(fetchAsset.mock.calls[0][1]).toMatchObject({ mode: 'same-origin', redirect: 'error', priority: 'low' });
  });

  it('shares assets across links and bounds speculative work per document', () => {
    for (const path of ['/models', '/models', '/tools', '/status']) {
      hover(`a[href="${path}"]`);
      vi.advanceTimersByTime(150);
    }
    expect(warmed()).toEqual(['/Models.abcd.js', '/shared.1234.js', '/Tools.efgh.js']);
  });

  it('does not warm download, personalized, callback, or unmarked links', () => {
    for (const selector of ['a[download]', 'a[href="/models?filter=private"]', 'a[href="/oauth/github"]', 'a:not([data-prefetch-route])']) {
      hover(selector);
      vi.advanceTimersByTime(150);
    }
    expect(warmed()).toEqual([]);
  });

  it('warms keyboard focus without treating the current page as a destination', () => {
    const models = document.querySelector<HTMLAnchorElement>('a[href="/models"]')!;
    const tools = document.querySelector<HTMLAnchorElement>('a[href="/tools"]')!;
    vi.spyOn(models, 'matches').withImplementation(() => true, () => {
      models.setAttribute('aria-current', 'page');
      models.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    });
    expect(warmed()).toEqual([]);
    vi.spyOn(tools, 'matches').withImplementation(() => true, () => {
      tools.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    });
    expect(warmed()).toEqual(['/Tools.efgh.js', '/shared.1234.js']);
  });

  it('skips hidden tabs, data saving, unfinished initial loads and touch hover', () => {
    const ready = vi.mocked(Object.getOwnPropertyDescriptor(document, 'readyState')!.get!);
    ready.mockReturnValue('interactive');
    hover('a[href="/models"]');
    vi.advanceTimersByTime(150);
    ready.mockReturnValue('complete');

    hover('a[href="/models"]');
    const visibility = vi.mocked(Object.getOwnPropertyDescriptor(document, 'visibilityState')!.get!);
    visibility.mockReturnValue('hidden');
    vi.advanceTimersByTime(150);
    visibility.mockReturnValue('visible');

    const connection = { saveData: true, effectiveType: '4g' };
    Object.defineProperty(navigator, 'connection', { configurable: true, value: connection });
    try {
      hover('a[href="/models"]');
      vi.advanceTimersByTime(150);
      connection.saveData = false;
      connection.effectiveType = 'slow-2g';
      hover('a[href="/models"]');
      vi.advanceTimersByTime(150);
    } finally {
      Reflect.deleteProperty(navigator, 'connection');
    }
    hover('a[href="/models"]', 'pointerover', 'touch');
    vi.advanceTimersByTime(150);
    expect(warmed()).toEqual([]);
  });

  it('warms one visible touch-drawer destination after a dwell, not offscreen or after closing', () => {
    vi.spyOn(window, 'matchMedia').mockReturnValue({ matches: true } as MediaQueryList);
    let notify!: IntersectionObserverCallback;
    const observer = { observe: vi.fn(), disconnect: vi.fn() };
    vi.stubGlobal('IntersectionObserver', class {
      /** constructor captures a callback so the test can control when drawer links are visible. */
      constructor(callback: IntersectionObserverCallback) {
        notify = callback;
        return observer;
      }
    });
    const models = document.querySelector('a[href="/models"]')!;
    const tools = document.querySelector('a[href="/tools"]')!;

    /** show simulates an intersection change on a drawer link. */
    function show(target: Element, isIntersecting: boolean) {
      notify([{ target, isIntersecting, intersectionRatio: isIntersecting ? 1 : 0 } as IntersectionObserverEntry],
        observer as unknown as IntersectionObserver);
    }

    const close = observeDrawerRoutePrefetch(document.body);
    show(models, true);
    vi.advanceTimersByTime(150);
    show(models, false);
    show(tools, true);
    vi.advanceTimersByTime(150);
    expect(warmed()).toEqual([]);
    close?.();
    vi.advanceTimersByTime(300);
    expect(warmed()).toEqual([]);

    const closeAgain = observeDrawerRoutePrefetch(document.body);
    show(tools, true);
    vi.advanceTimersByTime(300);
    expect(warmed()).toEqual(['/Tools.efgh.js', '/shared.1234.js']);
    expect(observer.disconnect).toHaveBeenCalled();
    closeAgain?.();
    expect(observeDrawerRoutePrefetch(document.body)).toBeUndefined();
  });

  it('stops pending work and removes listeners when uninstalled', () => {
    hover('a[href="/models"]');
    cleanup?.();
    cleanup = undefined;
    vi.advanceTimersByTime(150);
    hover('a[href="/tools"]');
    vi.advanceTimersByTime(150);
    expect(warmed()).toEqual([]);
  });
});
