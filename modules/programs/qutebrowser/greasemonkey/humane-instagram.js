// ==UserScript==
// @name         Humane Instagram
// @description  Following feed by default, with a themed stories tray. No story ads.
// @match        *://www.instagram.com/*
// @run-at       document-start
// @grant        none
// ==/UserScript==

(() => {
  // The following page does not preload the tray query, so its id is not in
  // the page. Instagram changes query ids on release; when this one goes
  // stale, the tray shows "Stories tray failed". Take the new id from the
  // PolarisStoriesV3TrayContainerQuery preloader on the home feed (/?variant=home).
  const TRAY_DOC_ID = '38657722893875056';
  const TRAY_ID = 'gm-following-stories';

  // Instagram registers a service worker for web push. qutebrowser does not
  // deliver web push. A debugger that attaches over CDP stops when it tries
  // to attach to the worker. Refuse new registrations and remove old ones.
  if (navigator.serviceWorker) {
    navigator.serviceWorker.register = () =>
      Promise.reject(new DOMException('Service workers are off on Instagram (Humane Instagram)', 'SecurityError'));
    navigator.serviceWorker
      .getRegistrations()
      .then((regs) => regs.forEach((r) => r.unregister()))
      .catch(() => {});
  }

  const isFollowing = () =>
    location.pathname === '/' && new URLSearchParams(location.search).get('variant') === 'following';

  // Bare / is the home (ranked) feed. Send it to the following feed. An
  // explicit ?variant=home is left alone. replace(), so Back does not loop.
  const isBareRoot = () => location.pathname === '/' && !new URLSearchParams(location.search).has('variant');
  function followingUrl() {
    const q = new URLSearchParams(location.search);
    q.set('variant', 'following');
    return '/?' + q.toString();
  }
  if (isBareRoot()) {
    location.replace(followingUrl());
    return;
  }

  // Feed pages: when the reader nears the end of the feed, Relay requests the
  // next 12 posts with one XHR. Its query name is only in a header. Hold that
  // request until the reader clicks More. Relay runs one page request at a
  // time, so it waits and asks for nothing else.
  const PAGE_QUERY = 'PolarisFeedRootPaginationCachedQuery_subscribe';
  const MORE_ID = 'humane-ig-more';
  let heldPage = null;
  let pagesLoaded = 1;
  const xhrProto = XMLHttpRequest.prototype;
  const xhrSetHeader = xhrProto.setRequestHeader;
  const xhrSend = xhrProto.send;
  xhrProto.setRequestHeader = function (name, value) {
    if (String(name).toLowerCase() === 'x-fb-friendly-name' && value === PAGE_QUERY) this.humanePage = true;
    return xhrSetHeader.call(this, name, value);
  };
  xhrProto.send = function (body) {
    // Only on the following feed: the button needs its header block, which
    // the home variant does not have.
    if (this.humanePage && isFollowing()) {
      heldPage = { xhr: this, body };
      renderMore();
      return;
    }
    return xhrSend.call(this, body);
  };
  function loadMore() {
    if (!heldPage) return;
    const { xhr, body } = heldPage;
    heldPage = null;
    pagesLoaded++;
    renderMore();
    xhrSend.call(xhr, body);
  }

  // The red dot on the Notifications heart is the only empty div in that
  // link. It is hidden until checkBadge() finds real activity and sets
  // ACTIVITY_CLASS on <html>.
  const ACTIVITY_CLASS = 'humane-ig-activity';
  const GLOBAL_CSS = `
html:not(.${ACTIVITY_CLASS}) a:has(svg[aria-label="Notifications"]) div:empty { display: none !important; }
`;
  function addGlobalStyle() {
    const root = document.documentElement;
    if (!root) {
      new MutationObserver((_, obs) => {
        if (document.documentElement) {
          obs.disconnect();
          addGlobalStyle();
        }
      }).observe(document, { childList: true });
      return;
    }
    const s = document.createElement('style');
    s.id = 'humane-instagram-global';
    s.textContent = GLOBAL_CSS;
    root.appendChild(s);
  }
  addGlobalStyle();

  const pageText = () => [...document.querySelectorAll('script')].map((s) => s.textContent).join('\n');
  const cookie = (n) => (document.cookie.match(new RegExp('(?:^|; )' + n + '=([^;]*)')) || [])[1];

  function tokens() {
    const t = pageText();
    const pick = (re) => (t.match(re) || [])[1];
    const dtsg = pick(/"DTSGInitialData",\[\],\{"token":"([^"]+)"/);
    let jz = 0;
    for (const c of dtsg || '') jz += c.charCodeAt(0);
    return {
      csrf: cookie('csrftoken'),
      actor: cookie('ds_user_id'),
      appId: pick(/"X-IG-App-ID":"(\d+)"/) || pick(/"appId":"(\d+)"/),
      lsd: pick(/"LSD",\[\],\{"token":"([^"]+)"/),
      dtsg,
      jazoest: '2' + jz,
    };
  }

  async function gql(name, docId, variables) {
    const k = tokens();
    const body = new URLSearchParams({
      av: k.actor || '',
      __a: '1',
      fb_dtsg: k.dtsg || '',
      jazoest: k.jazoest,
      lsd: k.lsd || '',
      fb_api_caller_class: 'RelayModern',
      fb_api_req_friendly_name: name,
      variables: typeof variables === 'string' ? variables : JSON.stringify(variables),
      server_timestamps: 'true',
      doc_id: docId,
    });
    const r = await fetch('/api/graphql', {
      method: 'POST',
      credentials: 'include',
      headers: {
        'content-type': 'application/x-www-form-urlencoded',
        'x-csrftoken': k.csrf || '',
        'x-ig-app-id': k.appId || '',
        'x-fb-lsd': k.lsd || '',
        'x-fb-friendly-name': name,
      },
      body,
    });
    return r.json();
  }

  async function fetchTray() {
    const j = await gql('PolarisStoriesV3TrayContainerQuery', TRAY_DOC_ID, {
      data: { is_following_feed: true, reason: 'web_home' },
    });
    const tray = j && j.data && j.data.xdt_api__v1__feed__reels_tray && j.data.xdt_api__v1__feed__reels_tray.tray;
    if (!Array.isArray(tray)) throw new Error('tray missing: ' + JSON.stringify(j.errors || j).slice(0, 200));
    return tray;
  }

  // The dot follows badge_count.total_count, which also counts Meta notices.
  // Instagram's own activity popup (PolarisNotificationsBannerV2) shows only
  // when these four counts add up to more than 0. Use the same test.
  const REAL_ACTIVITY = ['comments', 'likes', 'relationships', 'usertags'];
  const hasRealActivity = (counts) => REAL_ACTIVITY.some((k) => ((counts && counts[k]) || 0) > 0);

  function badgeFromPage() {
    const m = pageText().match(/"xdt_notification_badge":\{"badge_count":\{"total_count":\d+,"activity_badge_counts":(\{[^{}]*\})/);
    return m ? JSON.parse(m[1]) : null;
  }

  // The query id and variables come from the nav item preloader in the page,
  // so they follow Instagram releases.
  async function badgeFromServer() {
    const t = pageText();
    const i = t.indexOf('"queryName":"usePolarisNotificationsNavItemQuery"');
    if (i < 0) throw new Error('no badge preloader');
    const chunk = t.slice(t.lastIndexOf('"queryID"', i), i);
    const id = (chunk.match(/"queryID":"(\d+)"/) || [])[1];
    const vars = (chunk.match(/"variables":(\{.*\}),$/) || [])[1];
    if (!id || !vars) throw new Error('badge preloader unreadable');
    const j = await gql('usePolarisNotificationsNavItemQuery', id, vars);
    const b = j && j.data && j.data.xdt_notification_badge && j.data.xdt_notification_badge.badge_count;
    if (!b) throw new Error('badge missing');
    return b.activity_badge_counts;
  }

  // Fail open: if the counts cannot be read, the dot shows as Instagram
  // draws it, so a real notification is not hidden.
  // The page check at DOMContentLoaded is the first check. A start value of
  // 0 lets watchDot start a second, parallel check before it.
  let badgeCheckedAt = Date.now();
  async function checkBadge(server) {
    badgeCheckedAt = Date.now();
    let counts = null;
    try {
      counts = server ? await badgeFromServer() : badgeFromPage() || (await badgeFromServer());
    } catch (e) {
      counts = null;
    }
    document.documentElement.classList.toggle(ACTIVITY_CLASS, counts === null || hasRealActivity(counts));
  }

  // The dot can arrive live, without a page load. Check again when it
  // appears, at most every 30 s.
  const DOT = 'a:has(svg[aria-label="Notifications"]) div:empty';
  let dotShown = false;
  let dotLookAt = 0;
  function watchDot() {
    if (Date.now() - dotLookAt < 1000) return;
    dotLookAt = Date.now();
    const dot = !!document.querySelector(DOT);
    if (dot && !dotShown && Date.now() - badgeCheckedAt > 30000) checkBadge(true);
    dotShown = dot;
  }
  // A Meta notice keeps the dot element on the page. A new like then does
  // not add the element, so watchDot does not see it. Check the server on a
  // timer while the element is there.
  const DOT_RECHECK = 3 * 60 * 1000;
  setInterval(() => {
    if (document.hidden || Date.now() - badgeCheckedAt < DOT_RECHECK) return;
    if (document.querySelector(DOT)) checkBadge(true);
  }, 60 * 1000);

  const CSS = `
#${TRAY_ID} { position: relative; margin: 0 0 24px; }
#${TRAY_ID} .gm-row { display: flex; gap: 14px; overflow-x: auto;
  scrollbar-width: none; padding: 8px 9px 11px; }
#${TRAY_ID} .gm-row::-webkit-scrollbar { display: none; }
#${TRAY_ID} a.gm-item { flex: 0 0 auto; width: 90px; display: flex; flex-direction: column;
  align-items: center; gap: 0; text-decoration: none; color: var(--system-theme-fg, rgb(var(--ig-primary-text))); }
#${TRAY_ID} .gm-ring { width: 89px; height: 89px; border-radius: 50%; padding: 3px; box-sizing: border-box;
  /* Hyprland border order. The ends fall in the box corners outside the
     circle, so each visible hue shows once. */
  background: linear-gradient(45deg, var(--system-theme-red), var(--system-theme-orange),
    var(--system-theme-yellow), var(--system-theme-green), var(--system-theme-aqua),
    var(--system-theme-blue), var(--system-theme-purple)); }
#${TRAY_ID} .gm-ring.gm-besties { background: var(--system-theme-green); }
#${TRAY_ID} .gm-ring.gm-seen { background: var(--system-theme-bg2); padding: 1.5px; }
#${TRAY_ID} .gm-ring.gm-seen img { border-width: 6px; }
#${TRAY_ID} .gm-ring img { width: 100%; height: 100%; border-radius: 50%; display: block; object-fit: cover;
  border: 4.5px solid var(--system-theme-bg0, rgb(var(--ig-primary-background))); box-sizing: border-box; }
#${TRAY_ID} .gm-name { font-size: 12px; line-height: 16px; max-width: 80px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
#${TRAY_ID} .gm-muted { opacity: 0.5; }
#${TRAY_ID} button.gm-nav { position: absolute; top: 40px; width: 26px; height: 26px; border-radius: 50%;
  border: 0; cursor: pointer; background: var(--system-theme-fg); color: var(--system-theme-bg0); font-size: 15px; line-height: 26px;
  box-shadow: 0 0 4px color-mix(in srgb, var(--system-theme-bg_dim) 60%, transparent); }
#${TRAY_ID} button.gm-prev { left: 8px; }
#${TRAY_ID} button.gm-next { right: 8px; }
#${TRAY_ID} .gm-error { font-size: 12px; padding: 8px 4px; }
#${MORE_ID} { display: flex; flex-direction: column; align-items: center; gap: 10px; padding: 24px 0 48px;
  background: var(--system-theme-bg0); color: var(--system-theme-fg); font-size: 13px; }
#${MORE_ID} .humane-more-button { border: 0; border-radius: 8px; padding: 9px 20px; cursor: pointer;
  font-size: 14px; font-weight: 600; background: var(--system-theme-bg2); color: var(--system-theme-fg); }
/* fg on bg3 is below 4.5 on some palettes, so hover goes one step toward bg0. */
#${MORE_ID} .humane-more-button:hover { background: var(--system-theme-bg1); }
/* Relay shows its spinner while the page request is held. The More button
   exists only then, so hide a spinner block next to it. */
div:has(+ #${MORE_ID}):has([role="progressbar"]),
#${MORE_ID} + div:has([role="progressbar"]) { display: none !important; }
`;

  function addStyle() {
    if (document.getElementById(TRAY_ID + '-style')) return;
    const s = document.createElement('style');
    s.id = TRAY_ID + '-style';
    s.textContent = CSS;
    document.head.appendChild(s);
  }

  function el(tag, props, kids) {
    const e = document.createElement(tag);
    Object.assign(e, props || {});
    for (const k of kids || []) e.appendChild(k);
    return e;
  }

  const mod = (name) => {
    try {
      return window.require && window.require(name);
    } catch (e) {
      return null;
    }
  };

  // The Comet router dispatcher is a React context value. Walk up the
  // fiber tree from the tray to its provider.
  function routerDispatcher(node) {
    const ctxMod = mod('CometRouterDispatcherContext');
    const ctx = ctxMod && (ctxMod.default || ctxMod);
    if (!ctx) return null;
    const key = Object.keys(node).find((k) => k.startsWith('__reactFiber$'));
    let f = key ? node[key] : null;
    if (!f) {
      const main = document.querySelector('main');
      const mk = main && Object.keys(main).find((k) => k.startsWith('__reactFiber$'));
      f = mk ? main[mk] : null;
    }
    for (; f; f = f.return) {
      if (f.type && (f.type._context === ctx || f.type === ctx) && f.memoizedProps && f.memoizedProps.value) {
        const v = f.memoizedProps.value;
        if (typeof v.go === 'function') return v;
      }
    }
    return null;
  }

  // Story ads come from one pool (PolarisStoriesV3AdsPool). The viewer asks
  // it for the next ad between reels and treats null as "no ad". Patch the
  // class so it never fetches and never offers an ad. The module loads with
  // the feed chunk, so retry until it is there.
  let adsBlocked = false;
  let adsTry = 0;
  function blockStoryAds() {
    if (adsBlocked || Date.now() - adsTry < 500) return;
    adsTry = Date.now();
    const m = mod('PolarisStoriesV3AdsPool');
    const Pool = m && (m.default || m);
    const p = Pool && Pool.prototype;
    if (!p || typeof p.getNextAdWithIndex !== 'function' || typeof p.shouldFetch !== 'function') return;
    p.shouldFetch = () => false;
    p.getNextAdWithIndex = () => null;
    p.getAdsCount = () => 0;
    adsBlocked = true;
  }

  const isSeen = (reel) => (reel.latest_reel_media || 0) <= (reel.seen || 0);

  // Same reel list as usePolarisStoriesV3OpenFromTrayRelay: a muted reel
  // plays alone; a seen reel plays with all unmuted reels; an unseen reel
  // plays with the unseen, unmuted reels.
  function reelIdsFor(reel) {
    if (reel.muted) return [String(reel.id)];
    const all = isSeen(reel);
    return trayData.filter((r) => !r.muted && (all || !isSeen(r))).map((r) => String(r.id));
  }

  let traySessionId = crypto.randomUUID();

  // A full page load of /stories/<user>/ shows the "View as ...?" gate
  // (PolarisStoryTapToPlay) and plays one reel. The native tray calls the
  // router with passthrough props (the reel list), so the viewer goes on
  // to the next user. Modifier clicks keep the plain link.
  function openStory(ev) {
    if (ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    const a = ev.currentTarget;
    const href = a.getAttribute('href');
    const reel = trayData && trayData.find((r) => String(r.id) === a.dataset.reelId);
    blockStoryAds();
    const dispatcher = reel && routerDispatcher(a);
    if (dispatcher) {
      const seen = trayData.filter(isSeen).length;
      const cm = mod('PolarisStoriesV3ContainerModule');
      ev.preventDefault();
      dispatcher.go(href, {
        passthroughProps: {
          isSmallScreen: window.matchMedia('(max-width: 735px)').matches,
          loggingModule: cm && cm.ReelFeedTimeline,
          reelIds: reelIdsFor(reel),
          trayLoggingData: { newReelCount: trayData.length - seen, traySessionId, viewedReelCount: seen },
          viewerSessionId: crypto.randomUUID(),
        },
        productAttributionUpdateProps: { fromLink: { tap_point: 'reel_feed_timeline' }, linkContext: null },
      });
      return;
    }
    const nav = mod('PolarisNavigationUtils');
    if (!nav || typeof nav.openURL !== 'function') return;
    ev.preventDefault();
    nav.openURL(href);
  }

  function render(tray) {
    const row = el('div', { className: 'gm-row' });
    for (const reel of tray) {
      const u = reel.user || {};
      const unseen = !isSeen(reel);
      const ring = el('div', {
        className: 'gm-ring' + (!unseen ? ' gm-seen' : reel.has_besties_media ? ' gm-besties' : ''),
      }, [el('img', { src: u.profile_pic_url || '', alt: '', loading: 'lazy', referrerPolicy: 'origin' })]);
      const item = el('a', {
        className: 'gm-item' + (reel.muted ? ' gm-muted' : ''),
        href: '/stories/' + encodeURIComponent(u.username || '') + '/',
        title: u.username || '',
      }, [ring, el('span', { className: 'gm-name', textContent: u.username || '' })]);
      item.dataset.reelId = String(reel.id);
      item.addEventListener('click', openStory);
      row.appendChild(item);
    }
    const prev = el('button', { className: 'gm-nav gm-prev', textContent: '‹', type: 'button' });
    const next = el('button', { className: 'gm-nav gm-next', textContent: '›', type: 'button' });
    // qutebrowser turns off smooth scrolling (scrolling.smooth = false),
    // which also turns off scroll-behavior: smooth. Animate in JS.
    let anim = null;
    let target = 0;
    const slide = (dir) => {
      const max = row.scrollWidth - row.clientWidth;
      const base = anim ? target : row.scrollLeft;
      target = Math.max(0, Math.min(max, base + dir * row.clientWidth * 0.8));
      const from = row.scrollLeft;
      const t0 = performance.now();
      const dur = 300;
      if (anim) cancelAnimationFrame(anim);
      const step = (now) => {
        const p = Math.min(1, (now - t0) / dur);
        const e = 1 - Math.pow(1 - p, 3);
        row.scrollLeft = from + (target - from) * e;
        anim = p < 1 ? requestAnimationFrame(step) : null;
      };
      anim = requestAnimationFrame(step);
    };
    prev.onclick = () => slide(-1);
    next.onclick = () => slide(1);
    const sync = () => {
      prev.style.display = row.scrollLeft > 2 ? '' : 'none';
      next.style.display = row.scrollLeft + row.clientWidth < row.scrollWidth - 2 ? '' : 'none';
    };
    row.addEventListener('scroll', sync, { passive: true });
    requestAnimationFrame(sync);
    return [row, prev, next];
  }

  // The "← Following" header is the back link to the home variant.
  // Two levels up is the 32 px header block above the first post.
  function findHeader() {
    const a = document.querySelector('main a[href^="/?variant=home"]');
    return a && a.parentElement && a.parentElement.parentElement;
  }

  // The native tray spans the whole feed column, past the post column on
  // both sides (80 px each at 1440 px). Match the column width at run time.
  function widen(box) {
    const feed = box.parentElement;
    const column = feed && feed.parentElement;
    if (!column) return;
    const fit = () => {
      const over = Math.max(0, (column.clientWidth - feed.clientWidth) / 2);
      box.style.marginLeft = box.style.marginRight = -over + 'px';
    };
    fit();
    new ResizeObserver(fit).observe(column);
  }

  // The More button goes at the end of the feed column (the parent of the
  // header block). The feed list is virtualized, but the column end stays.
  function renderMore() {
    let box = document.getElementById(MORE_ID);
    if (!heldPage) {
      if (box) box.remove();
      return;
    }
    const header = findHeader();
    const column = header && header.parentElement;
    // With no place for the button, a held request stops the feed for good.
    // Send it, so the feed pages as Instagram does.
    if (!column) {
      loadMore();
      return;
    }
    addStyle();
    if (!box) {
      box = el('div', { id: MORE_ID });
      const label = el('div', { className: 'humane-more-label' });
      const button = el('button', { type: 'button', className: 'humane-more-button' });
      button.addEventListener('click', loadMore);
      box.append(label, button);
    }
    if (box.parentElement !== column || box !== column.lastElementChild) column.appendChild(box);
    // This runs from the MutationObserver, and each text write is a mutation.
    // Write only on change, or the observer calls this again without end.
    const label = box.querySelector('.humane-more-label');
    const button = box.querySelector('.humane-more-button');
    const labelText = 'End of page ' + pagesLoaded;
    const buttonText = 'Load page ' + (pagesLoaded + 1);
    if (label.textContent !== labelText) label.textContent = labelText;
    if (button.textContent !== buttonText) button.textContent = buttonText;
  }

  let trayData = null;
  let loading = null;
  // First-seen order of reel ids. The server puts unseen reels first, so a
  // refetch reorders the tray. Keep the order stable, as the native tray does.
  const order = new Map();

  function stableOrder(tray) {
    for (const r of tray) if (!order.has(String(r.id))) order.set(String(r.id), order.size);
    return tray.slice().sort((a, b) => order.get(String(a.id)) - order.get(String(b.id)));
  }

  // Fetch the tray again and redraw it in place, so seen rings update after
  // the story viewer closes (a client-side route change, not a page load).
  async function refresh() {
    const box = document.getElementById(TRAY_ID);
    if (!box) return;
    let tray;
    try {
      tray = stableOrder(await fetchTray());
    } catch (e) {
      return;
    }
    trayData = tray;
    traySessionId = crypto.randomUUID();
    const old = box.querySelector('.gm-row');
    const left = old ? old.scrollLeft : 0;
    box.replaceChildren(...render(trayData));
    const row = box.querySelector('.gm-row');
    if (row) row.scrollLeft = left;
  }

  let lastHref = location.href;
  let refreshTimer = null;
  // In-app links to / (logo, Home icon) are client-side route changes.
  // Swap the URL through the app history; fall back to a full load.
  function redirectBareRoot() {
    if (!isBareRoot()) return false;
    const url = followingUrl();
    const h = mod('browserHistory_DO_NOT_USE');
    if (h && h.browserHistory && typeof h.browserHistory.replace === 'function') {
      h.browserHistory.replace(url);
      setTimeout(() => {
        if (isFollowing() && !findHeader() && !document.getElementById(TRAY_ID)) location.replace(url);
      }, 3000);
    } else {
      location.replace(url);
    }
    return true;
  }

  function onRouteChange() {
    if (location.href === lastHref) return;
    lastHref = location.href;
    if (redirectBareRoot()) return;
    // Do not send the held request here. A post modal or the story viewer
    // changes the URL, but the feed stays on the page under it. If the feed
    // goes, renderMore finds no header and sends the request.
    if (!isFollowing()) return;
    // A rebuilt feed drops the tray; ensure() then fetches, not reuses.
    if (!document.getElementById(TRAY_ID)) trayData = null;
    else refresh();
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(refresh, 1500);
  }

  async function ensure() {
    if (!isFollowing()) return;
    const header = findHeader();
    if (!header) return;
    if (document.getElementById(TRAY_ID)) return;
    addStyle();
    const box = el('div', { id: TRAY_ID });
    header.style.display = 'none';
    header.parentElement.insertBefore(box, header);
    widen(box);
    try {
      if (!trayData) {
        trayData = stableOrder(await (loading = loading || fetchTray()));
        loading = null;
        traySessionId = crypto.randomUUID();
      }
      box.replaceChildren(...render(trayData));
    } catch (e) {
      loading = null;
      box.replaceChildren(el('div', { className: 'gm-error', textContent: 'Stories tray failed: ' + e.message }));
    }
  }

  new MutationObserver(() => {
    blockStoryAds();
    watchDot();
    if (heldPage) renderMore();
    onRouteChange();
    ensure();
  }).observe(document, { childList: true, subtree: true });
  window.addEventListener('popstate', onRouteChange);
  blockStoryAds();
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', () => checkBadge(false), { once: true });
  } else {
    checkBadge(false);
  }
  ensure();
})();
