// Limit speculative traffic per document. React Router continues to own navigation and data loading.
const MAX_ROUTES = 2;
const HOVER_DELAY_MS = 120;
const MOBILE_DWELL_MS = 250;
const NAV_LINK = 'a[data-prefetch-route]';
let observeDrawer: ((navigation: HTMLElement) => (() => void) | undefined) | undefined;

/** observeDrawerRoutePrefetch starts touch-only speculation for the open drawer and returns its cleanup. */
export function observeDrawerRoutePrefetch(navigation: HTMLElement): (() => void) | undefined {
  return observeDrawer?.(navigation);
}

/** installRoutePrefetch warms the HTTP cache on primary-navigation intent and returns a cleanup callback. */
export function installRoutePrefetch(): (() => void) | undefined {
  const manifest = document.getElementById('one-api-route-assets')?.textContent;
  if (!manifest) return;
  let routes: Map<string, string[]>;
  try {
    routes = new Map<string, string[]>(Object.entries(JSON.parse(manifest)));
  } catch {
    // A missing or unusable hint must never interrupt the page.
    return;
  }
  const warmedRoutes = new Set<string>();
  let warmedFromDrawer = false;
  const warmedAssets = new Set<string>();
  let hoverTimer: number | undefined;

  /** canWarm keeps speculative work off the initial load, background tabs, and constrained connections. */
  function canWarm() {
    const { connection } = navigator as Navigator & {
      connection?: { saveData?: boolean; effectiveType?: string };
    };
    return document.readyState === 'complete' && document.visibilityState === 'visible'
      && navigator.onLine && !connection?.saveData && !connection?.effectiveType?.endsWith('2g');
  }

  /** eligible checks that an anchor points to an unvisited, allowlisted, plain same-origin route. */
  function eligible(anchor: HTMLAnchorElement) {
    return anchor.isConnected && !anchor.hasAttribute('download') && (!anchor.target || anchor.target === '_self')
      && anchor.origin === location.origin && !anchor.search && !anchor.hash
      && anchor.getAttribute('aria-current') !== 'page' && anchor.pathname !== location.pathname
      && Boolean(routes.get(anchor.pathname)?.length) && !warmedRoutes.has(anchor.pathname);
  }

  /** targetLink returns the marked navigation link containing the event source, if one exists. */
  function targetLink(event: Event) {
    return event.target instanceof Element ? event.target.closest<HTMLAnchorElement>(NAV_LINK) : null;
  }

  /** warm caches the exact static files, without evaluating modules, mounting pages, or sending API requests. */
  function warm(anchor: HTMLAnchorElement) {
    if (!canWarm() || warmedRoutes.size >= MAX_ROUTES || !eligible(anchor)) return false;
    const assets = routes.get(anchor.pathname);
    if (!assets?.length) return false;
    warmedRoutes.add(anchor.pathname);
    for (const asset of assets) {
      if (warmedAssets.has(asset)) continue;
      warmedAssets.add(asset);
      // Fetch, rather than import, so a failed hint cannot poison the module cache. Don't follow redirects.
      void fetch(new URL(asset, location.origin), { mode: 'same-origin', redirect: 'error', priority: 'low' })
        .then(async (response) => {
          if (response.ok) await response.arrayBuffer();
          else await response.body?.cancel();
        })
        .catch(() => {
          // A speculative failure must not change normal navigation or report an application error.
        });
    }
    return true;
  }

  /** cancelHover drops pending work when the pointer only passes through a link. */
  function cancelHover() {
    window.clearTimeout(hoverTimer);
  }

  /** onPointerOver schedules prefetch only for a sustained mouse or pen hover. */
  function onPointerOver(event: PointerEvent) {
    if (event.pointerType === 'touch') return;
    const anchor = targetLink(event);
    if (!anchor || !eligible(anchor) || !canWarm() || (event.relatedTarget instanceof Node && anchor.contains(event.relatedTarget))) return;
    cancelHover();
    hoverTimer = window.setTimeout(() => warm(anchor), HOVER_DELAY_MS);
  }

  /** onPointerOut cancels the delayed hint when the pointer leaves its link. */
  function onPointerOut(event: PointerEvent) {
    const anchor = targetLink(event);
    if (anchor && !(event.relatedTarget instanceof Node && anchor.contains(event.relatedTarget))) cancelHover();
  }

  /** onFocus warms a primary link on keyboard focus, without depending on mouse hover. */
  function onFocus(event: FocusEvent) {
    const anchor = targetLink(event);
    if (anchor?.matches(':focus-visible')) warm(anchor);
  }

  /** observeVisibleDrawer warms at most one route that stays visible in a user-opened touch drawer. */
  function observeVisibleDrawer(navigation: HTMLElement) {
    if (!canWarm() || warmedFromDrawer || !window.matchMedia('(hover: none) and (pointer: coarse)').matches
      || typeof IntersectionObserver !== 'function') return;

    const links = [...navigation.querySelectorAll<HTMLAnchorElement>(NAV_LINK)].filter(eligible);
    const visible = new Set<Element>();
    let candidate: HTMLAnchorElement | undefined;
    let timer: number | undefined;

    const observer = new IntersectionObserver((entries) => {
      for (const entry of entries) {
        if (entry.isIntersecting && entry.intersectionRatio >= 0.5) visible.add(entry.target);
        else visible.delete(entry.target);
      }
      const next = links.find((link) => visible.has(link) && eligible(link));
      if (next === candidate) return;
      window.clearTimeout(timer);
      candidate = next;
      if (next) timer = window.setTimeout(() => {
        if (warmedFromDrawer || !warm(next)) return;
        warmedFromDrawer = true;
        observer.disconnect();
      }, MOBILE_DWELL_MS);
    }, { threshold: 0.5 });

    for (const link of links) observer.observe(link);
    return () => {
      window.clearTimeout(timer);
      observer.disconnect();
    };
  }

  observeDrawer = observeVisibleDrawer;
  document.addEventListener('pointerover', onPointerOver);
  document.addEventListener('pointerout', onPointerOut);
  document.addEventListener('focusin', onFocus);
  return () => {
    observeDrawer = undefined;
    cancelHover();
    document.removeEventListener('pointerover', onPointerOver);
    document.removeEventListener('pointerout', onPointerOut);
    document.removeEventListener('focusin', onFocus);
  };
}
