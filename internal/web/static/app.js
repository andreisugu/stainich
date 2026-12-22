/* Stainich Web UI — zero-framework, zero-build, zero external requests. */
(function () {
  'use strict';

  var API = '/api';
  var TOKEN_KEY = 'stainich.token';
  var DEVICE_KEY = 'stainich.device';
  var ADMIN_KEY = 'stainich.admin';
  var PAGE_SIZE = 100;
  var IS_MOBILE = function () { return window.matchMedia('(max-width: 900px)').matches; };

  var state = {
    token: '',
    user: null,
    shellBuilt: false,
    activeNav: null,
    feed: [],
    feedParams: {},
    feedPage: 0,
    feedNextPage: 1,
    feedLoading: false,
    feedDone: false,
    feedSeq: 0,
    feedEl: null,
    feedSentinel: null,
    emptyEl: null,
    feedObserver: null,
    feedMode: '',
    albumContext: null,
    albumPins: {},
    people: [],
    peopleCache: {},
    showUnnamed: false,
    showHidden: false,
    sharedKey: '',
    sharedLink: null,
    sharePassword: '',
    adminTimer: null,
    searchTimer: null,
    lightbox: { open: false, items: [], index: 0 },
    slideshow: { active: false, timer: null },
    zoom: { scale: 1, x: 0, y: 0, dragging: false, startX: 0, startY: 0, pointers: {}, pinchDist: 0 },
    lb: null,
    activeModal: null,
    uploading: false,
    feedPath: '/search/metadata',
    selectMode: false,
    selectToggle: null,
    selectAnchor: null,
    selected: new Set()
  };

  var MONTH_FMT = new Intl.DateTimeFormat(undefined, { month: 'long', year: 'numeric' });
  var DATE_FMT = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });
  var DAY_FMT = new Intl.DateTimeFormat(undefined, { month: 'long', day: 'numeric' });
  var thumbhashCache = new Map();
  var lazyObserver = null;

  /* ---------------- tiny DOM helpers ---------------- */

  function $(sel, root) { return (root || document).querySelector(sel); }
  function $$(sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); }

  function el(tag, cls, text) {
    var node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined && text !== null) node.textContent = text;
    return node;
  }

  function icon(name, cls) {
    var svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('class', 'icon' + (cls ? ' ' + cls : ''));
    svg.setAttribute('aria-hidden', 'true');
    svg.setAttribute('focusable', 'false');
    var use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
    use.setAttribute('href', '#i-' + name);
    svg.appendChild(use);
    return svg;
  }

  function actionButton(label, iconName, onClick, variant) {
    var b = el('button', 'btn' + (variant ? ' btn-' + variant : ''));
    b.type = 'button';
    if (iconName) b.appendChild(icon(iconName));
    if (label) b.appendChild(el('span', 'btn-label', label));
    if (label) { b.title = label; b.setAttribute('aria-label', label); }
    if (onClick) b.addEventListener('click', onClick);
    return b;
  }

  function iconButton(name, label, onClick, cls) {
    var b = el('button', 'icon-btn' + (cls ? ' ' + cls : ''));
    b.type = 'button';
    b.title = label;
    b.setAttribute('aria-label', label);
    b.appendChild(icon(name));
    if (onClick) b.addEventListener('click', onClick);
    return b;
  }

  function loadingBlock() {
    var wrap = el('div', 'empty');
    wrap.appendChild(el('span', 'spinner'));
    wrap.appendChild(el('p', '', 'Loading…'));
    return wrap;
  }

  function updateBodyLock() {
    var locked = state.lightbox.open || $('#modal-root').children.length > 0;
    document.body.classList.toggle('modal-open', locked);
  }

  /* ---------------- theme: system / dark / light ---------------- */

  var THEME_KEY = 'stainich_theme';
  var THEME_MODES = ['system', 'dark', 'light'];
  var THEME_COLORS = { dark: '#0a0c10', light: '#f6f7f9' };

  function storedTheme() {
    try {
      var mode = localStorage.getItem(THEME_KEY);
      if (THEME_MODES.indexOf(mode) >= 0) return mode;
    } catch (e) { /* private mode */ }
    return 'system';
  }

  function systemTheme() {
    try {
      return window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
    } catch (e) { return 'dark'; }
  }

  function applyTheme(mode) {
    var resolved = mode === 'system' ? systemTheme() : mode;
    // "system" clears the attribute so the CSS media query decides; an
    // explicit mode pins data-theme and beats the OS preference.
    if (mode === 'system') document.documentElement.removeAttribute('data-theme');
    else document.documentElement.setAttribute('data-theme', mode);
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute('content', THEME_COLORS[resolved] || THEME_COLORS.dark);
    updateThemeButton();
  }

  function cycleTheme() {
    var next = THEME_MODES[(THEME_MODES.indexOf(storedTheme()) + 1) % THEME_MODES.length];
    try { localStorage.setItem(THEME_KEY, next); } catch (e) { /* private mode */ }
    applyTheme(next);
  }

  function updateThemeButton() {
    var btn = document.getElementById('theme-toggle');
    if (!btn) return;
    var mode = storedTheme();
    var next = THEME_MODES[(THEME_MODES.indexOf(mode) + 1) % THEME_MODES.length];
    var label = mode.charAt(0).toUpperCase() + mode.slice(1);
    var nextLabel = next.charAt(0).toUpperCase() + next.slice(1);
    btn.title = 'Theme: ' + label + ' (click for ' + nextLabel + ')';
    btn.setAttribute('aria-label', 'Theme: ' + label + '. Activate to switch to ' + nextLabel);
    var use = btn.querySelector('use');
    if (use) use.setAttribute('href', '#i-theme-' + mode);
    var text = btn.querySelector('.theme-btn-label');
    if (text) text.textContent = label;
  }

  // Follow the OS while in "system" mode, so a schedule change re-themes the
  // open tab without a reload.
  function watchSystemTheme() {
    try {
      var mq = window.matchMedia('(prefers-color-scheme: light)');
      var onChange = function () { if (storedTheme() === 'system') applyTheme('system'); };
      if (mq.addEventListener) mq.addEventListener('change', onChange);
      else if (mq.addListener) mq.addListener(onChange);
    } catch (e) { /* older browsers */ }
  }

  // Applied the moment this deferred script runs, before the first view
  // renders, so an explicit choice never flashes the wrong palette.
  applyTheme(storedTheme());
  watchSystemTheme();

  /* ---------------- API + session ---------------- */

  function ApiError(message, status) {
    this.name = 'ApiError';
    this.message = message || 'Request failed';
    this.status = status || 0;
  }
  ApiError.prototype = Object.create(Error.prototype);

  async function api(path, options) {
    options = options || {};
    var headers = new Headers(options.headers || {});
    if (!options.skipAuth && state.token) headers.set('Authorization', 'Bearer ' + state.token);
    var body = options.body;
    if (options.json !== undefined) {
      headers.set('Content-Type', 'application/json');
      body = JSON.stringify(options.json);
    }
    var res = await fetch(API + path, {
      method: options.method || 'GET',
      headers: headers,
      body: body,
      credentials: 'same-origin',
      cache: 'no-store'
    });
    if (res.status === 401 && !options.skipAuth && state.token && state.shellBuilt) {
      clearSession();
      toast('Session expired — please sign in again', 'error');
      renderLogin();
    }
    if (!res.ok) {
      var msg = res.statusText || ('HTTP ' + res.status);
      try {
        var data = await res.json();
        msg = data.message || data.error || msg;
      } catch (e) { /* not JSON */ }
      throw new ApiError(msg, res.status);
    }
    if (res.status === 204) return null;
    var type = res.headers.get('content-type') || '';
    if (type.indexOf('application/json') !== -1) return res.json();
    return res.text();
  }

  function normalizeUser(raw) {
    var u = raw && (raw.user || raw);
    if (!u) return null;
    return {
      id: u.id || u.userId || '',
      email: u.email || u.userEmail || '',
      name: u.name || u.email || u.userEmail || 'User',
      isAdmin: !!u.isAdmin,
      storageLabel: u.storageLabel || '',
      profileImagePath: u.profileImagePath || ''
    };
  }

  function saveSession(token) {
    state.token = token;
    try { localStorage.setItem(TOKEN_KEY, token); } catch (e) { /* private mode */ }
    var cookie = 'immich_access_token=' + token + '; Path=/; Max-Age=2592000; SameSite=Lax';
    if (location.protocol === 'https:') cookie += '; Secure';
    document.cookie = cookie;
  }

  function clearSession() {
    state.token = '';
    state.user = null;
    state.albumPins = {};
    try { localStorage.removeItem(TOKEN_KEY); } catch (e) { /* ignore */ }
    try { localStorage.removeItem(ADMIN_KEY); } catch (e) { /* ignore */ }
    var cookie = 'immich_access_token=; Path=/; Max-Age=0; SameSite=Lax';
    if (location.protocol === 'https:') cookie += '; Secure';
    document.cookie = cookie;
  }

  function adminHint() {
    try { return localStorage.getItem(ADMIN_KEY) === '1'; } catch (e) { return false; }
  }

  function rememberAdmin(flag) {
    try {
      if (flag) localStorage.setItem(ADMIN_KEY, '1');
      else localStorage.removeItem(ADMIN_KEY);
    } catch (e) { /* ignore */ }
  }

  function deviceId() {
    var id = '';
    try { id = localStorage.getItem(DEVICE_KEY) || ''; } catch (e) { /* ignore */ }
    if (!id) {
      id = 'stainich-web-' + Math.random().toString(36).slice(2) + Date.now().toString(36);
      try { localStorage.setItem(DEVICE_KEY, id); } catch (e) { /* ignore */ }
    }
    return id;
  }

  /* ---------------- toasts + modals ---------------- */

  function toast(message, kind) {
    var root = $('#toast-root');
    if (!root) return;
    var node = el('div', 'toast' + (kind ? ' ' + kind : ''));
    node.appendChild(icon(kind === 'error' ? 'close' : kind === 'success' ? 'check' : 'info'));
    node.appendChild(el('span', '', message));
    root.appendChild(node);
    setTimeout(function () {
      node.classList.add('leaving');
      setTimeout(function () { node.remove(); }, 200);
    }, 3600);
  }

  function openModal(title, opts) {
    opts = opts || {};
    var backdrop = el('div', 'modal-backdrop');
    var modal = el('div', 'modal' + (opts.wide ? ' wide' : ''));
    var head = el('div', 'modal-head');
    var heading = el('div', 'modal-title', title);
    var closeBtn = iconButton('close', 'Close', function () { close(); }, 'modal-close');
    head.appendChild(heading);
    head.appendChild(closeBtn);
    var body = el('div', 'modal-body');
    var foot = el('div', 'modal-foot');
    modal.appendChild(head);
    modal.appendChild(body);
    if (opts.footer !== false) modal.appendChild(foot);
    backdrop.appendChild(modal);
    $('#modal-root').appendChild(backdrop);
    updateBodyLock();

    function close(result) {
      if (!backdrop.parentNode) return;
      backdrop.remove();
      if (state.activeModal === close) state.activeModal = null;
      updateBodyLock();
      if (opts.onClose) opts.onClose(result);
    }
    state.activeModal = close;
    backdrop.addEventListener('click', function (e) { if (e.target === backdrop) close(); });
    return { root: backdrop, modal: modal, body: body, foot: foot, close: close };
  }

  function confirmDialog(title, message, confirmLabel, danger) {
    return new Promise(function (resolve) {
      var m = openModal(title, { onClose: function () { resolve(false); } });
      m.body.appendChild(el('p', '', message));
      var cancel = actionButton('Cancel', null, function () { resolve(false); m.close(); }, 'ghost');
      var ok = actionButton(confirmLabel || 'Confirm', null, function () { resolve(true); m.close(); }, danger ? 'danger' : 'primary');
      m.foot.appendChild(cancel);
      m.foot.appendChild(ok);
      setTimeout(function () { ok.focus(); }, 30);
    });
  }

  function promptDialog(title, labelText, value, confirmLabel) {
    return new Promise(function (resolve) {
      var m = openModal(title, { onClose: function () { resolve(null); } });
      var field = el('div', 'field');
      var label = el('label', '', labelText);
      label.htmlFor = 'prompt-input';
      var input = el('input', 'input');
      input.id = 'prompt-input';
      input.value = value || '';
      input.autocomplete = 'off';
      field.appendChild(label);
      field.appendChild(input);
      m.body.appendChild(field);
      var cancel = actionButton('Cancel', null, function () { resolve(null); m.close(); }, 'ghost');
      var ok = actionButton(confirmLabel || 'Save', null, function () {
        var v = input.value.trim();
        if (!v) { input.focus(); return; }
        resolve(v);
        m.close();
      }, 'primary');
      m.foot.appendChild(cancel);
      m.foot.appendChild(ok);
      input.addEventListener('keydown', function (e) {
        if (e.key === 'Enter') { e.preventDefault(); ok.click(); }
      });
      setTimeout(function () { input.focus(); input.select(); }, 40);
    });
  }

  function showSecret(secret) {
    var m = openModal('API key created', { wide: true });
    m.body.appendChild(el('p', '', 'Copy this key now. It is shown once and cannot be recovered later.'));
    m.body.appendChild(codeBlock(secret));
    m.foot.appendChild(actionButton('Done', null, m.close, 'primary'));
  }

  function codeBlock(text) {
    var box = el('div', 'code-block');
    var code = el('code', '', text);
    var copy = iconButton('copy', 'Copy', function () { copyText(text); }, '');
    box.appendChild(code);
    box.appendChild(copy);
    return box;
  }

  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { toast('Copied to clipboard', 'success'); }).catch(function () { toast('Could not copy', 'error'); });
      return;
    }
    var input = el('input', '');
    input.value = text;
    document.body.appendChild(input);
    input.select();
    try { document.execCommand('copy'); toast('Copied to clipboard', 'success'); } catch (e) { toast('Could not copy', 'error'); }
    input.remove();
  }

  /* ---------------- formatting ---------------- */

  function parseDate(value) {
    if (!value) return null;
    var d = value instanceof Date ? value : new Date(value);
    return isNaN(d.getTime()) ? null : d;
  }

  function assetDate(asset) {
    return parseDate(asset.fileCreatedAt) || parseDate(asset.localDateTime) ||
      parseDate(asset.exifInfo && asset.exifInfo.dateTimeOriginal) || parseDate(asset.createdAt) ||
      new Date(0);
  }

  function monthKey(d) {
    return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0');
  }

  function monthLabel(d) {
    try { return MONTH_FMT.format(d); } catch (e) { return 'Unknown date'; }
  }

  function formatDateTime(value) {
    var d = parseDate(value);
    if (!d || d.getTime() === 0) return 'Unknown';
    try { return DATE_FMT.format(d); } catch (e) { return 'Unknown'; }
  }

  /* Go marshals a zero time.Time as "0001-01-01T00:00:00Z" — omitempty does not
     skip structs — so "never happened" arrives as a date that Intl happily
     renders as "Jan 1, 1". Admin status uses this to fall back to a dash. */
  function formatMaybeDateTime(value, fallback) {
    var d = parseDate(value);
    if (!d || d.getTime() === 0 || d.getUTCFullYear() <= 1) return fallback;
    try { return DATE_FMT.format(d); } catch (e) { return fallback; }
  }

  function pad2(n) { return n < 10 ? '0' + n : String(n); }

  function formatDuration(ms) {
    var total = Math.max(0, Math.round((Number(ms) || 0) / 1000));
    var h = Math.floor(total / 3600);
    var m = Math.floor((total % 3600) / 60);
    var s = total % 60;
    return h ? h + ':' + pad2(m) + ':' + pad2(s) : m + ':' + pad2(s);
  }

  function humanBytes(n) {
    n = Number(n) || 0;
    if (n < 1024) return n + ' B';
    var units = ['KB', 'MB', 'GB', 'TB', 'PB'];
    var i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
    return (n >= 10 ? n.toFixed(0) : n.toFixed(1)) + ' ' + units[i];
  }

  function assetRatio(asset) {
    var w = Number(asset.width || (asset.exifInfo && asset.exifInfo.exifImageWidth) || 0);
    var h = Number(asset.height || (asset.exifInfo && asset.exifInfo.exifImageHeight) || 0);
    if (w > 0 && h > 0) return Math.min(2.6, Math.max(0.45, w / h));
    return 1;
  }

  function filenameOf(asset) {
    return asset.originalFileName || (asset.type === 'VIDEO' ? 'Video' : 'Photo');
  }

  function hashHue(text) {
    var h = 0;
    for (var i = 0; i < text.length; i++) h = ((h * 31) + text.charCodeAt(i)) | 0;
    return Math.abs(h) % 360;
  }

  /* ---------------- thumbnails ---------------- */

  /* shareQuery is the one place a shared-link request gets its credentials:
     every asset, preview, video and archive request repeats the key, and the
     link password too once the visitor has unlocked it. */
  function shareQuery(key) {
    var query = 'key=' + encodeURIComponent(key);
    if (state.sharePassword) query += '&password=' + encodeURIComponent(state.sharePassword);
    return query;
  }

  function assetURL(id, kind, size, key) {
    var url = '/api/assets/' + encodeURIComponent(id) + '/' + kind;
    var query = [];
    if (size) query.push('size=' + encodeURIComponent(size));
    if (key) query.push(shareQuery(key));
    return query.length ? url + '?' + query.join('&') : url;
  }

  function shareHidesMetadata() {
    var link = state.sharedLink;
    return !!(state.sharedKey && link && (link.showMetadata === false || link.showExif === false));
  }

  function placeholderURL(asset) {
    var hash = asset.thumbhash;
    if (!hash || !window.ThumbHash) return '';
    if (thumbhashCache.has(hash)) return thumbhashCache.get(hash);
    try {
      var url = window.ThumbHash.thumbHashToDataURL(window.ThumbHash.base64ToBytes(hash));
      thumbhashCache.set(hash, url);
      if (thumbhashCache.size > 400) {
        var first = thumbhashCache.keys().next();
        if (!first.done) thumbhashCache.delete(first.value);
      }
      return url;
    } catch (e) {
      return '';
    }
  }

  function setupLazyLoader() {
    if (lazyObserver || !('IntersectionObserver' in window)) return;
    lazyObserver = new IntersectionObserver(function (entries) {
      entries.forEach(function (entry) {
        if (!entry.isIntersecting) return;
        var img = entry.target;
        lazyObserver.unobserve(img);
        if (img.dataset.src) {
          img.src = img.dataset.src;
          delete img.dataset.src;
        }
      });
    }, { rootMargin: '700px 0px' });
  }

  function lazyLoad(img) {
    if (!lazyObserver) {
      if (img.dataset.src) { img.src = img.dataset.src; delete img.dataset.src; }
      return;
    }
    lazyObserver.observe(img);
  }

  /* ---------------- tiles + feed ---------------- */

  function buildTile(asset) {
    var tile = el('div', 'tile');
    tile.dataset.id = asset.id;
    tile.tabIndex = 0;
    tile.setAttribute('role', 'button');
    tile.setAttribute('aria-label', filenameOf(asset) + ', ' + formatDateTime(assetDate(asset)));
    tile.style.setProperty('--h', String(hashHue(asset.id || filenameOf(asset))));

    var thumb = el('div', 'tile-thumb');
    thumb.style.aspectRatio = String(assetRatio(asset));

    var phURL = placeholderURL(asset);
    if (phURL) {
      var ph = el('img', 'tile-ph');
      ph.alt = '';
      ph.decoding = 'async';
      ph.src = phURL;
      thumb.appendChild(ph);
    } else {
      var fallback = el('div', 'tile-fallback');
      fallback.appendChild(icon(asset.type === 'VIDEO' ? 'video' : 'image'));
      thumb.appendChild(fallback);
    }

    var img = el('img', 'tile-img');
    img.alt = filenameOf(asset);
    img.loading = 'lazy';
    img.decoding = 'async';
    img.dataset.src = assetURL(asset.id, 'thumbnail', 'thumbnail', state.sharedKey);
    img.addEventListener('load', function () {
      img.classList.add('loaded');
      thumb.classList.add('loaded');
    });
    img.addEventListener('error', function () {
      img.remove();
      if (!phURL) {
        var fb = el('div', 'tile-fallback');
        fb.appendChild(icon('image'));
        thumb.appendChild(fb);
      }
    });
    thumb.appendChild(img);
    lazyLoad(img);

    if (asset.type === 'VIDEO') {
      var videoBadge = el('span', 'badge badge-video');
      videoBadge.appendChild(icon('play'));
      videoBadge.appendChild(el('span', '', formatDuration(asset.duration)));
      thumb.appendChild(videoBadge);
    }
    if (asset.isFavorite) {
      var favBadge = el('span', 'badge badge-fav');
      favBadge.appendChild(icon('heart'));
      thumb.appendChild(favBadge);
    }

    var check = el('span', 'tile-check');
    check.appendChild(icon('check'));
    thumb.appendChild(check);

    if (state.feedMode === 'trash') {
      var restoreBtn = el('button', 'tile-action restore');
      restoreBtn.type = 'button';
      restoreBtn.title = 'Restore';
      restoreBtn.setAttribute('aria-label', 'Restore photo');
      restoreBtn.appendChild(icon('restore'));
      restoreBtn.addEventListener('click', function (e) {
        e.preventDefault();
        e.stopPropagation();
        restoreAsset(asset);
      });
      thumb.appendChild(restoreBtn);
    } else if (state.albumContext) {
      var removeBtn = el('button', 'tile-action');
      removeBtn.type = 'button';
      removeBtn.title = 'Remove from album';
      removeBtn.setAttribute('aria-label', 'Remove from album');
      removeBtn.appendChild(icon('close'));
      removeBtn.addEventListener('click', function (e) {
        e.preventDefault();
        e.stopPropagation();
        removeAssetFromAlbum(asset, removeBtn);
      });
      thumb.appendChild(removeBtn);
    }

    tile.appendChild(thumb);

    tile.addEventListener('click', function (e) {
      if (state.selectMode) {
        e.preventDefault();
        toggleSelect(asset.id, e.shiftKey);
        return;
      }
      openLightbox(asset.id);
    });
    tile.addEventListener('keydown', function (e) {
      if (e.key !== 'Enter' && e.key !== ' ') return;
      e.preventDefault();
      if (state.selectMode) toggleSelect(asset.id, e.shiftKey);
      else openLightbox(asset.id);
    });
    return tile;
  }

  function appendAssetGroups(container, items) {
    if (!items || !items.length) return;
    var section = container.lastElementChild;
    while (section && !section.classList.contains('month')) section = section.previousElementSibling;
    var grid = section ? section.querySelector('.grid') : null;
    var key = section ? section.dataset.month : '';

    items.forEach(function (asset) {
      var d = assetDate(asset);
      var k = monthKey(d);
      if (!section || k !== key) {
        section = el('section', 'month');
        section.dataset.month = k;
        section.appendChild(el('h2', 'month-title', monthLabel(d)));
        grid = el('div', 'grid');
        section.appendChild(grid);
        container.appendChild(section);
        key = k;
      }
      grid.appendChild(buildTile(asset));
    });
  }

  function startFeed(feedEl, params) {
    state.feed = [];
    state.feedParams = params || {};
    state.feedPage = 0;
    state.feedNextPage = 1;
    state.feedLoading = false;
    state.feedDone = false;
    state.feedPath = '/search/metadata';
    state.feedTotal = 0;
    state.feedSeq++;
    feedEl.replaceChildren();
    updateFeedEmpty();
  }

  function updateFeedEmpty() {
    if (!state.emptyEl) return;
    state.emptyEl.hidden = !(state.feedDone && state.feed.length === 0 && !state.feedLoading);
    if (state.feedSentinel) state.feedSentinel.hidden = state.feedDone;
  }

  async function loadFeedPage() {
    if (state.feedLoading || state.feedDone || !state.feedEl) return;
    var seq = state.feedSeq;
    var feedEl = state.feedEl;
    state.feedLoading = true;
    if (state.feedSentinel) state.feedSentinel.hidden = false;
    updateFeedEmpty();

    var page = state.feedNextPage || (state.feedPage + 1);
    var body = Object.assign({ page: page, size: PAGE_SIZE, order: 'desc', withExif: true }, state.feedParams);

    try {
      var res = await api(state.feedPath, { method: 'POST', json: body });
      if (seq !== state.feedSeq) return;
      /* Immich v4 answers both search endpoints with assets alone: no albums, no
         facets, and no total. Every field below is optional, and the cursor is
         nextCursor before nextPage. */
      var items = [];
      var meta = res;
      if (Array.isArray(res)) {
        items = res;
      } else if (res && res.assets) {
        meta = res.assets;
        items = (res.assets && res.assets.items) || [];
      } else if (res) {
        items = res.items || [];
      }
      if (!Array.isArray(items)) items = [];
      state.feedPage = page;
      state.feed = state.feed.concat(items);
      state.feedTotal = Number(meta && meta.total) || state.feed.length;
      var next = meta && (meta.nextCursor || meta.nextPage);
      var nextPage = Number(next);
      if (isFinite(nextPage) && nextPage > page) {
        state.feedNextPage = nextPage;
      } else if (items.length >= PAGE_SIZE) {
        state.feedNextPage = page + 1;
      } else {
        state.feedNextPage = null;
      }
      if (!state.feedNextPage || !items.length) state.feedDone = true;
      appendAssetGroups(feedEl, items);
    } catch (err) {
      if (seq !== state.feedSeq) return;
      state.feedDone = true;
      toast(err.message || 'Could not load photos', 'error');
    } finally {
      if (seq === state.feedSeq) {
        state.feedLoading = false;
        updateFeedEmpty();
      }
    }
  }

  function feedObserverStart() {
    if (state.feedObserver) state.feedObserver.disconnect();
    if (!state.feedSentinel || !('IntersectionObserver' in window)) return;
    state.feedObserver = new IntersectionObserver(function (entries) {
      if (entries.some(function (e) { return e.isIntersecting; })) loadFeedPage();
    }, { rootMargin: '1000px 0px' });
    state.feedObserver.observe(state.feedSentinel);
  }

  function renderFeedView(opts) {
    setActiveNav(opts.nav);
    var actions = (opts.actions || []).slice();
    if (opts.selectable !== false) actions.push(selectToggleButton());
    setHeader(opts.title, opts.subtitle, actions);
    var view = $('#view');
    view.replaceChildren();

    var page = el('div', 'feed-page');
    var feed = el('div', 'feed');
    var sentinel = el('div', 'feed-sentinel');
    sentinel.appendChild(el('span', 'spinner'));
    var empty = el('div', 'empty');
    empty.hidden = true;
    empty.appendChild(icon(opts.emptyIcon || 'photos'));
    empty.appendChild(el('h3', '', opts.emptyTitle || 'No photos yet'));
    empty.appendChild(el('p', '', opts.emptyText || 'Upload your first photo or video to get started.'));
    if (opts.emptyAction) empty.appendChild(opts.emptyAction);
    page.appendChild(feed);
    page.appendChild(sentinel);
    page.appendChild(empty);
    view.appendChild(page);

    state.emptyEl = empty;
    state.feedSentinel = sentinel;
    state.feedEl = feed;
    state.feedMode = opts.mode || '';
    startFeed(feed, opts.params || {});
    feedObserverStart();
    loadFeedPage();
  }

  /* ---------------- feed views ---------------- */

  function viewPhotos() {
    renderFeedView({
      nav: 'photos',
      title: 'Photos',
      subtitle: 'Your library, newest first',
      mode: 'timeline',
      params: {},
      emptyTitle: 'Your library is empty',
      emptyText: 'Upload photos or videos, or point Stainich at your WebDAV libraries from the Admin page.',
      emptyAction: actionButton('Upload photos', 'upload', function () { navigate('/upload'); }, 'primary')
    });
  }

  function viewFavorites() {
    renderFeedView({
      nav: 'favorites',
      title: 'Favorites',
      subtitle: 'The moments you love',
      mode: 'favorites',
      params: { isFavorite: true },
      emptyIcon: 'heart',
      emptyTitle: 'No favorites yet',
      emptyText: 'Tap the heart in the full-screen viewer to keep a photo close.'
    });
  }

  function viewArchive() {
    renderFeedView({
      nav: 'archive',
      title: 'Archive',
      subtitle: 'Hidden from the timeline, kept safe',
      mode: 'archive',
      params: { visibility: 'archive' },
      emptyIcon: 'archive',
      emptyTitle: 'Archive is empty',
      emptyText: 'Archived photos stay here until you restore or delete them.'
    });
  }

  function viewTrash() {
    renderFeedView({
      nav: 'trash',
      title: 'Trash',
      subtitle: 'Deleted items stay here until you empty the trash',
      mode: 'trash',
      params: { isTrashed: true },
      actions: [actionButton('Empty trash', 'trash', emptyTrash, 'danger')],
      emptyIcon: 'trash',
      emptyTitle: 'Trash is empty',
      emptyText: 'Photos you delete from the timeline will appear here.'
    });
  }

  async function emptyTrash() {
    var ok = await confirmDialog('Empty trash?', 'Every photo and video in the trash will be permanently deleted. This cannot be undone.', 'Empty trash', true);
    if (!ok) return;
    try {
      await api('/trash/empty', { method: 'POST' });
      toast('Trash emptied', 'success');
      viewTrash();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function restoreAsset(asset) {
    try {
      await api('/trash/restore/assets', { method: 'POST', json: { ids: [asset.id] } });
      removeAssetFromFeed(asset.id);
      toast('Restored to the timeline', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  function removeAssetFromFeed(id) {
    state.feed = state.feed.filter(function (a) { return a.id !== id; });
    state.selected.delete(id);
    var tile = document.querySelector('.tile[data-id="' + id + '"]');
    if (tile) {
      var month = tile.closest('.month');
      tile.remove();
      if (month && !month.querySelector('.tile')) month.remove();
    }
    updateFeedEmpty();
  }

  async function removeAssetFromAlbum(asset, btn) {
    if (!state.albumContext) return;
    if (btn) btn.disabled = true;
    try {
      await api('/albums/' + encodeURIComponent(state.albumContext.id) + '/assets', { method: 'DELETE', json: { ids: [asset.id] } });
      removeAssetFromFeed(asset.id);
      toast('Removed from album', 'success');
    } catch (err) {
      if (btn) btn.disabled = false;
      toast(err.message, 'error');
    }
  }

  /* ---------------- multi-select + bulk actions ---------------- */

  function selectToggleButton() {
    var button = actionButton(state.selectMode ? 'Done' : 'Select', 'select', toggleSelectMode, 'ghost');
    button.classList.toggle('on', state.selectMode);
    state.selectToggle = button;
    return button;
  }

  function selectRootEl() {
    return document.querySelector('.share-body') || document.querySelector('#view .feed-page') || document.querySelector('#view');
  }

  function toggleSelectMode() {
    state.selectMode = !state.selectMode;
    var root = selectRootEl();
    if (root) root.classList.toggle('selecting', state.selectMode);
    if (!state.selectMode) {
      state.selected.clear();
      state.selectAnchor = null;
    }
    if (state.selectToggle) {
      setButtonLabel(state.selectToggle, state.selectMode ? 'Done' : 'Select');
      state.selectToggle.classList.toggle('on', state.selectMode);
    }
    syncSelectionUI();
  }

  function clearSelectMode() {
    state.selectMode = false;
    state.selectToggle = null;
    state.selectAnchor = null;
    state.selected.clear();
    $$('.selecting').forEach(function (node) { node.classList.remove('selecting'); });
    syncSelectionUI();
  }

  function clearSelection() {
    state.selected.clear();
    state.selectAnchor = null;
    syncSelectionUI();
  }

  function selectAllLoaded() {
    state.feed.forEach(function (asset) { state.selected.add(asset.id); });
    syncSelectionUI();
  }

  /* Shift+click extends from the last touched tile to this one, in feed order. */
  function toggleSelect(id, extend) {
    var selected = state.selected;
    var anchor = state.selectAnchor && state.feed.findIndex(function (a) { return a.id === state.selectAnchor; });
    if (extend && anchor >= 0) {
      var target = state.feed.findIndex(function (a) { return a.id === id; });
      if (target >= 0) {
        var want = !selected.has(id);
        for (var i = Math.min(anchor, target); i <= Math.max(anchor, target); i++) {
          if (want) selected.add(state.feed[i].id);
          else selected.delete(state.feed[i].id);
        }
        syncSelectionUI();
        return;
      }
    }
    if (selected.has(id)) selected.delete(id);
    else selected.add(id);
    state.selectAnchor = id;
    syncSelectionUI();
  }

  function syncSelectionUI() {
    $$('.tile').forEach(function (tile) {
      tile.classList.toggle('selected', state.selected.has(tile.dataset.id));
    });
    renderSelectionBar();
  }

  function selectionBar() {
    var bar = document.getElementById('selection-bar');
    if (bar) return bar;
    bar = el('div', 'selection-bar');
    bar.id = 'selection-bar';
    bar.hidden = true;
    document.body.appendChild(bar);
    return bar;
  }

  function barButton(label, iconName, onClick, variant) {
    var button = actionButton(label, iconName, onClick, variant);
    button.classList.add('btn-sm');
    return button;
  }

  function renderSelectionBar() {
    var bar = selectionBar();
    var count = state.selected.size;
    if (!state.selectMode || count === 0) {
      bar.hidden = true;
      bar.replaceChildren();
      return;
    }
    var share = !!state.sharedKey;
    var mode = state.feedMode;
    var allowDownload = !share || !state.sharedLink || state.sharedLink.allowDownload !== false;

    bar.replaceChildren();
    bar.appendChild(el('span', 'sel-count', count + ' selected'));
    bar.appendChild(barButton('Select all', 'check', selectAllLoaded, 'ghost'));
    bar.appendChild(barButton('Clear', 'close', clearSelection, 'ghost'));
    var sep = el('span', 'sel-sep');
    bar.appendChild(sep);
    if (allowDownload) bar.appendChild(barButton('Download ZIP', 'download', bulkDownloadZip, 'primary'));
    if (!share) {
      bar.appendChild(barButton('Add to album', 'albums', bulkAddToAlbum, 'ghost'));
      if (mode !== 'trash') {
        bar.appendChild(barButton('Favorite', 'heart', bulkFavorite, 'ghost'));
        bar.appendChild(barButton('Trash', 'trash', bulkTrash, 'danger'));
      }
    }
    if (mode === 'trash' || mode === 'archive') {
      bar.appendChild(barButton(mode === 'archive' ? 'Restore from archive' : 'Restore', 'restore', bulkRestore, 'ghost'));
    }
    bar.hidden = false;
  }

  function selectionIds() {
    return Array.from(state.selected);
  }

  function archiveBaseName() {
    if (state.albumContext) return state.albumContext.name || 'album';
    var title = $('#page-title');
    var text = title && title.textContent ? title.textContent.trim() : '';
    return text && text !== 'Stainich' ? text : 'stainich-photos';
  }

  async function bulkDownloadZip() {
    var ids = selectionIds();
    if (!ids.length) return;
    var name = archiveBaseName();
    var url = API + '/download/archive';
    if (state.sharedKey) url += '?' + shareQuery(state.sharedKey);
    var headers = new Headers({ 'Content-Type': 'application/json' });
    if (state.token) headers.set('Authorization', 'Bearer ' + state.token);
    try {
      var res = await fetch(url, {
        method: 'POST',
        headers: headers,
        credentials: 'same-origin',
        body: JSON.stringify({ assetIds: ids, archiveName: name })
      });
      if (!res.ok) {
        var message = res.status === 401 ? 'Downloads are not available on this link' : 'Could not build the archive';
        try {
          var data = await res.json();
          message = data.message || data.error || message;
        } catch (e) { /* not JSON */ }
        throw new ApiError(message, res.status);
      }
      var blob = await res.blob();
      var href = URL.createObjectURL(blob);
      var link = el('a', '');
      link.href = href;
      link.download = name + '.zip';
      document.body.appendChild(link);
      link.click();
      link.remove();
      setTimeout(function () { URL.revokeObjectURL(href); }, 10000);
      toast('Saved ' + ids.length + ' item' + (ids.length === 1 ? '' : 's') + ' as a ZIP', 'success');
      clearSelection();
    } catch (err) {
      toast(err.message || 'Could not download the selection', 'error');
    }
  }

  function bulkAddToAlbum() {
    openAlbumPicker(selectionIds());
  }

  async function bulkFavorite() {
    var ids = selectionIds();
    if (!ids.length) return;
    try {
      await api('/assets', { method: 'PUT', json: { ids: ids, isFavorite: true } });
      ids.forEach(function (id) {
        var asset = state.feed.find(function (a) { return a.id === id; });
        if (!asset) return;
        asset.isFavorite = true;
        syncTileFavorite(asset);
      });
      toast(ids.length + ' added to favorites', 'success');
      clearSelection();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function bulkTrash() {
    var ids = selectionIds();
    if (!ids.length) return;
    var ok = await confirmDialog('Move to trash?',
      'The ' + ids.length + ' selected item' + (ids.length === 1 ? '' : 's') + ' will move to the trash and can be restored later.',
      'Move to trash', true);
    if (!ok) return;
    try {
      await api('/assets', { method: 'DELETE', json: { ids: ids } });
      ids.forEach(removeAssetFromFeed);
      toast('Moved to trash', 'success');
      clearSelection();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function bulkRestore() {
    var ids = selectionIds();
    if (!ids.length) return;
    var fromArchive = state.feedMode === 'archive';
    try {
      if (fromArchive) {
        await api('/assets', { method: 'PUT', json: { ids: ids, visibility: 'timeline' } });
      } else {
        await api('/trash/restore/assets', { method: 'POST', json: { ids: ids } });
      }
      ids.forEach(removeAssetFromFeed);
      toast(fromArchive ? 'Restored from archive' : 'Restored to the timeline', 'success');
      clearSelection();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function openAlbumPicker(ids) {
    if (!ids || !ids.length) return;
    var m = openModal('Add to album');
    m.body.appendChild(el('p', '', ids.length === 1
      ? 'Choose an album for this item.'
      : 'Choose an album for these ' + ids.length + ' items.'));
    var listWrap = el('div', 'modal-list');
    listWrap.appendChild(loadingBlock());
    m.body.appendChild(listWrap);
    m.foot.appendChild(actionButton('New album', 'plus', async function () {
      var name = await promptDialog('New album', 'Album name', '', 'Create');
      if (!name) return;
      try {
        await api('/albums', { method: 'POST', json: { albumName: name, assetIds: ids } });
        m.close();
        toast('Added to ' + name, 'success');
        clearSelection();
      } catch (err) { toast(err.message, 'error'); }
    }, 'primary'));

    try {
      var albums = albumsFrom(await api('/albums'));
      listWrap.replaceChildren();
      if (!albums.length) {
        listWrap.appendChild(el('p', 'faint', 'No albums yet — create one below.'));
        return;
      }
      albums.forEach(function (album) {
        var item = el('button', 'modal-list-item');
        item.type = 'button';
        var cover = el('div', 'album-cover');
        if (album.albumThumbnailAssetId) {
          var img = el('img', '');
          img.alt = '';
          img.src = assetURL(album.albumThumbnailAssetId, 'thumbnail', 'thumbnail');
          cover.appendChild(img);
        } else {
          cover.appendChild(icon('albums'));
        }
        item.appendChild(cover);
        item.appendChild(el('strong', '', album.albumName || album.name || 'Untitled album'));
        item.appendChild(el('span', '', (album.assetCount || 0) + ' items'));
        item.addEventListener('click', async function () {
          item.disabled = true;
          try {
            await api('/albums/' + encodeURIComponent(album.id) + '/assets', { method: 'PUT', json: { ids: ids } });
            m.close();
            toast('Added to ' + (album.albumName || album.name), 'success');
            clearSelection();
          } catch (err) {
            item.disabled = false;
            toast(err.message, 'error');
          }
        });
        listWrap.appendChild(item);
      });
    } catch (err) {
      listWrap.replaceChildren(el('p', 'faint', err.message));
    }
  }

  /* ---------------- lightbox ---------------- */

  function ensureLightbox() {
    if (state.lb) return state.lb;

    var root = el('div', 'lightbox');
    root.hidden = true;
    root.id = 'lightbox';
    root.setAttribute('role', 'dialog');
    root.setAttribute('aria-modal', 'true');
    root.setAttribute('aria-label', 'Photo viewer');

    var bar = el('div', 'lb-bar');
    var close = iconButton('close', 'Close viewer', function () { closeLightbox(); });
    var titleWrap = el('div', 'lb-title');
    var title = el('strong', '', '');
    var subtitle = el('span', '', '');
    titleWrap.appendChild(title);
    titleWrap.appendChild(subtitle);

    var tools = el('div', 'lb-tools');
    var fav = iconButton('heart', 'Toggle favorite', toggleFavorite);
    var zoom = iconButton('zoom', 'Zoom', toggleZoom);
    var albumBtn = iconButton('albums', 'Add to album', openAddToAlbum);
    var shareBtn = iconButton('share', 'Create share link', openShareLink);
    var removeBtn = iconButton('minus', 'Remove from album', removeCurrentFromAlbum);
    var restoreBtn = iconButton('restore', 'Restore', restoreCurrent);
    var trashBtn = iconButton('trash', 'Move to trash', trashCurrent);
    var download = el('a', 'icon-btn');
    download.title = 'Download original';
    download.setAttribute('aria-label', 'Download original');
    download.appendChild(icon('download'));
    var infoBtn = iconButton('info', 'Info', toggleInfo);
    var slidesBtn = iconButton('play', 'Slideshow (P)', toggleSlideshow);
    tools.appendChild(fav);
    tools.appendChild(zoom);
    tools.appendChild(albumBtn);
    tools.appendChild(shareBtn);
    tools.appendChild(removeBtn);
    tools.appendChild(restoreBtn);
    tools.appendChild(trashBtn);
    tools.appendChild(download);
    tools.appendChild(infoBtn);
    tools.appendChild(slidesBtn);

    bar.appendChild(close);
    bar.appendChild(titleWrap);
    bar.appendChild(tools);

    var body = el('div', 'lb-body');
    var stage = el('div', 'lb-stage');
    var prev = el('button', 'lb-nav lb-prev');
    prev.type = 'button';
    prev.title = 'Previous';
    prev.setAttribute('aria-label', 'Previous photo');
    prev.appendChild(icon('chevron-left'));
    var next = el('button', 'lb-nav lb-next');
    next.type = 'button';
    next.title = 'Next';
    next.setAttribute('aria-label', 'Next photo');
    next.appendChild(icon('chevron-right'));
    var media = el('div', 'lb-media');
    stage.appendChild(prev);
    stage.appendChild(media);
    stage.appendChild(next);

    var infoPanel = el('aside', 'lb-info');
    var handle = el('div', 'lb-sheet-handle');
    var infoHead = el('div', 'lb-info-head');
    infoHead.appendChild(el('div', 'lb-info-title', 'Details'));
    var infoClose = iconButton('close', 'Close details', toggleInfo);
    infoHead.appendChild(infoClose);
    var infoBody = el('div', 'lb-info-body');
    infoPanel.appendChild(handle);
    infoPanel.appendChild(infoHead);
    infoPanel.appendChild(infoBody);

    body.appendChild(stage);
    body.appendChild(infoPanel);
    root.appendChild(bar);
    root.appendChild(body);
    document.body.appendChild(root);

    prev.addEventListener('click', function () { lightboxStep(-1); });
    next.addEventListener('click', function () { lightboxStep(1); });

    var touchStart = null;
    stage.addEventListener('touchstart', function (e) {
      if (state.zoom.scale > 1) { touchStart = null; return; }
      if (e.touches.length !== 1 || e.target.closest('video')) { touchStart = null; return; }
      touchStart = { x: e.touches[0].clientX, y: e.touches[0].clientY };
    }, { passive: true });
    stage.addEventListener('touchend', function (e) {
      if (!touchStart) return;
      var t = e.changedTouches[0];
      var dx = t.clientX - touchStart.x;
      var dy = t.clientY - touchStart.y;
      touchStart = null;
      if (Math.abs(dx) > 55 && Math.abs(dx) > Math.abs(dy) * 1.3) {
        if (dx < 0) lightboxStep(1); else lightboxStep(-1);
      }
    }, { passive: true });

    media.addEventListener('wheel', onLightboxWheel, { passive: false });
    media.addEventListener('dblclick', onLightboxDoubleClick);
    media.addEventListener('pointerdown', onLightboxPointerDown);
    media.addEventListener('pointermove', onLightboxPointerMove);
    media.addEventListener('pointerup', onLightboxPointerUp);
    media.addEventListener('pointercancel', onLightboxPointerUp);

    state.lb = {
      root: root, title: title, subtitle: subtitle, fav: fav, zoom: zoom,
      albumBtn: albumBtn, shareBtn: shareBtn, removeBtn: removeBtn,
      restoreBtn: restoreBtn, trashBtn: trashBtn, download: download,
      infoBtn: infoBtn, infoPanel: infoPanel, infoBody: infoBody,
      slidesBtn: slidesBtn,
      media: media, stage: stage, prev: prev, next: next
    };
    return state.lb;
  }

  function currentLightboxAsset() {
    if (!state.lightbox.open) return null;
    return state.lightbox.items[state.lightbox.index] || null;
  }

  function openLightbox(id) {
    var index = state.feed.findIndex(function (a) { return a.id === id; });
    if (index < 0) return;
    state.lightbox.items = state.feed;
    state.lightbox.index = index;
    state.lightbox.open = true;
    var lb = ensureLightbox();
    lb.root.hidden = false;
    lb.infoPanel.hidden = false;
    lb.infoPanel.classList.remove('open');
    lb.infoBtn.classList.remove('active');
    if (shareHidesMetadata()) lb.infoPanel.hidden = true;
    updateBodyLock();
    showLightboxAsset();
  }

  function closeLightbox() {
    if (state.slideshow.timer) stopSlideshow();
    resetZoom(false);
    if (!state.lb) { state.lightbox.open = false; return; }
    state.lb.media.replaceChildren();
    state.lb.root.hidden = true;
    state.lb.infoPanel.classList.remove('open');
    state.lightbox.open = false;
    state.lightbox.items = [];
    updateBodyLock();
  }

  function lightboxStep(delta) {
    if (!state.lightbox.open) return;
    var i = state.lightbox.index + delta;
    if (i < 0 || i >= state.lightbox.items.length) return;
    var lb = state.lb;
    var video = lb.media.querySelector('video');
    if (video) video.pause();
    state.lightbox.index = i;
    showLightboxAsset();
  }

  function stopSlideshow() {
    if (state.slideshow.timer) clearInterval(state.slideshow.timer);
    state.slideshow.timer = null;
    state.slideshow.active = false;
    if (state.lb && state.lb.slidesBtn) {
      state.lb.slidesBtn.classList.remove('active');
      state.lb.slidesBtn.title = 'Slideshow (P)';
    }
  }

  function toggleSlideshow() {
    if (!state.lightbox.open || !state.lb) return;
    if (state.slideshow.timer) { stopSlideshow(); return; }
    if (state.lightbox.items.length < 2) return;
    var video = state.lb.media.querySelector('video');
    if (video) video.pause();
    if (state.lightbox.index >= state.lightbox.items.length - 1) {
      state.lightbox.index = 0;
      showLightboxAsset();
    }
    state.slideshow.active = true;
    state.slideshow.timer = setInterval(function () {
      if (!state.lightbox.open) { stopSlideshow(); return; }
      var next = state.lightbox.index + 1;
      state.lightbox.index = next >= state.lightbox.items.length ? 0 : next;
      showLightboxAsset();
    }, 3000);
    state.lb.slidesBtn.classList.add('active');
    state.lb.slidesBtn.title = 'Stop slideshow (P)';
  }

  function showLightboxAsset() {
    var asset = currentLightboxAsset();
    if (!asset) { closeLightbox(); return; }
    var lb = state.lb;
    var shareKey = state.sharedKey || '';
    var canManage = !shareKey;

    lb.title.textContent = filenameOf(asset);
    lb.subtitle.textContent = formatDateTime(assetDate(asset)) + ' · ' + (state.lightbox.index + 1) + ' / ' + state.lightbox.items.length;
    lb.media.replaceChildren();
    resetZoom(false);
    lb.zoom.classList.remove('active');

    if (asset.type === 'VIDEO') {
      var video = el('video', 'lb-video');
      video.controls = true;
      video.autoplay = true;
      video.playsInline = true;
      video.preload = 'metadata';
      video.src = assetURL(asset.id, 'video/playback', '', shareKey);
      var poster = placeholderURL(asset);
      if (poster) video.poster = poster;
      lb.media.appendChild(video);
      lb.zoom.hidden = true;
    } else {
      // The grid already loaded this thumbnail, so show it instantly as the
      // base layer and crossfade the (separate, on-demand) preview over it.
      var wrap = el('div', 'lb-img-wrap');
      var base = el('img', 'lb-img lb-img-base');
      base.alt = '';
      base.decoding = 'async';
      base.src = assetURL(asset.id, 'thumbnail', 'thumbnail', shareKey);
      base.addEventListener('error', function () { base.hidden = true; });
      var img = el('img', 'lb-img lb-img-full');
      img.alt = filenameOf(asset);
      img.decoding = 'async';
      img.setAttribute('aria-hidden', 'true');
      img.addEventListener('load', function () {
        if (img.isConnected) img.classList.add('loaded');
      });
      img.addEventListener('error', function () {
        if (img.isConnected) img.hidden = true;
      });
      wrap.appendChild(base);
      wrap.appendChild(img);
      lb.media.appendChild(wrap);
      img.src = assetURL(asset.id, 'thumbnail', 'preview', shareKey);
      lb.zoom.hidden = false;
    }

    lb.fav.hidden = !canManage;
    lb.albumBtn.hidden = !canManage;
    lb.shareBtn.hidden = !canManage;
    lb.trashBtn.hidden = !canManage || state.feedMode === 'trash';
    lb.removeBtn.hidden = !canManage || !state.albumContext;
    lb.restoreBtn.hidden = !canManage || (state.feedMode !== 'trash' && state.feedMode !== 'archive');
    lb.restoreBtn.title = state.feedMode === 'archive' ? 'Restore from archive' : 'Restore from trash';
    lb.slidesBtn.hidden = state.lightbox.items.length < 2;
    lb.infoBtn.hidden = shareHidesMetadata();
    lb.download.hidden = !!shareKey && state.sharedLink && state.sharedLink.allowDownload === false;
    lb.fav.classList.toggle('active', !!asset.isFavorite);

    lb.download.href = assetURL(asset.id, 'original', '', shareKey);
    lb.download.setAttribute('download', filenameOf(asset));
    lb.prev.disabled = state.lightbox.index <= 0;
    lb.next.disabled = state.lightbox.index >= state.lightbox.items.length - 1;

    renderLightboxInfo(asset);

    for (var step = -1; step <= 1; step += 2) {
      var neighbour = state.lightbox.items[state.lightbox.index + step];
      if (neighbour && neighbour.type !== 'VIDEO') {
        var preload = new Image();
        preload.src = assetURL(neighbour.id, 'thumbnail', 'preview', shareKey);
      }
    }
  }

  var ZOOM_MAX = 4;

  function clampZoomPan() {
    var media = state.lb && state.lb.media;
    if (!media) return;
    var rect = media.getBoundingClientRect();
    var maxX = rect.width * (state.zoom.scale - 1) / 2 + 24;
    var maxY = rect.height * (state.zoom.scale - 1) / 2 + 24;
    state.zoom.x = Math.max(-maxX, Math.min(maxX, state.zoom.x));
    state.zoom.y = Math.max(-maxY, Math.min(maxY, state.zoom.y));
  }

  function applyZoom(animate) {
    var wrap = state.lb && state.lb.media.querySelector('.lb-img-wrap');
    if (!wrap) return;
    wrap.style.transition = animate ? 'transform .18s ease' : 'none';
    if (animate) { void wrap.offsetWidth; }
    wrap.style.transform = 'translate(' + state.zoom.x + 'px, ' + state.zoom.y + 'px) scale(' + state.zoom.scale + ')';
    var zoomed = state.zoom.scale > 1.01;
    wrap.classList.toggle('zoomed', zoomed);
    if (state.lb) state.lb.zoom.classList.toggle('active', zoomed);
  }

  function zoomAt(next, clientX, clientY, animate) {
    var media = state.lb && state.lb.media;
    if (!media) return;
    var rect = media.getBoundingClientRect();
    var px = clientX - (rect.left + rect.width / 2);
    var py = clientY - (rect.top + rect.height / 2);
    var old = state.zoom.scale;
    var scale = Math.max(1, Math.min(ZOOM_MAX, next));
    if (scale === old) return;
    var ratio = scale / old;
    state.zoom.x = px - (px - state.zoom.x) * ratio;
    state.zoom.y = py - (py - state.zoom.y) * ratio;
    state.zoom.scale = scale;
    if (scale === 1) { state.zoom.x = 0; state.zoom.y = 0; }
    clampZoomPan();
    applyZoom(!!animate);
  }

  function zoomCentered(next, animate) {
    var media = state.lb && state.lb.media;
    if (!media) return;
    var rect = media.getBoundingClientRect();
    zoomAt(next, rect.left + rect.width / 2, rect.top + rect.height / 2, animate);
  }

  function resetZoom(animate) {
    state.zoom.scale = 1;
    state.zoom.x = 0;
    state.zoom.y = 0;
    state.zoom.pointers = {};
    state.zoom.dragging = false;
    state.zoom.pinchDist = 0;
    var wrap = state.lb && state.lb.media.querySelector('.lb-img-wrap');
    if (wrap) wrap.classList.remove('grabbing');
    applyZoom(!!animate);
  }

  function toggleZoom() {
    if (!state.lightbox.open || !state.lb || state.lb.media.querySelector('video')) return;
    zoomCentered(state.zoom.scale > 1.01 ? 1 : 2, true);
  }

  function onLightboxWheel(e) {
    if (!state.lightbox.open || !state.lb || state.lb.media.querySelector('video')) return;
    e.preventDefault();
    zoomAt(state.zoom.scale * (e.deltaY < 0 ? 1.18 : 1 / 1.18), e.clientX, e.clientY, false);
  }

  function onLightboxDoubleClick(e) {
    if (!state.lightbox.open || !state.lb || state.lb.media.querySelector('video')) return;
    e.preventDefault();
    zoomAt(state.zoom.scale > 1.01 ? 1 : 2, e.clientX, e.clientY, true);
  }

  function onLightboxPointerDown(e) {
    if (!state.lightbox.open || !state.lb || state.zoom.scale <= 1 || state.lb.media.querySelector('video')) return;
    if (e.target.closest('.lb-nav, .lb-tools, .lb-bar')) return;
    state.zoom.pointers[e.pointerId] = { x: e.clientX, y: e.clientY };
    var ids = Object.keys(state.zoom.pointers);
    var wrap = state.lb.media.querySelector('.lb-img-wrap');
    if (ids.length === 1) {
      state.zoom.dragging = true;
      state.zoom.startX = e.clientX - state.zoom.x;
      state.zoom.startY = e.clientY - state.zoom.y;
      if (wrap && wrap.setPointerCapture) { try { wrap.setPointerCapture(e.pointerId); } catch (_) {} }
      if (wrap) wrap.classList.add('grabbing');
    } else if (ids.length === 2) {
      var a = state.zoom.pointers[ids[0]], b = state.zoom.pointers[ids[1]];
      state.zoom.pinchDist = Math.hypot(a.x - b.x, a.y - b.y);
      state.zoom.dragging = false;
    }
    e.preventDefault();
  }

  function onLightboxPointerMove(e) {
    var p = state.zoom.pointers[e.pointerId];
    if (!p) return;
    p.x = e.clientX;
    p.y = e.clientY;
    var ids = Object.keys(state.zoom.pointers);
    if (ids.length >= 2) {
      var a = state.zoom.pointers[ids[0]], b = state.zoom.pointers[ids[1]];
      var dist = Math.hypot(a.x - b.x, a.y - b.y);
      if (state.zoom.pinchDist > 0 && dist > 0) {
        zoomAt(state.zoom.scale * dist / state.zoom.pinchDist, (a.x + b.x) / 2, (a.y + b.y) / 2, false);
      }
      state.zoom.pinchDist = dist;
    } else if (state.zoom.dragging) {
      state.zoom.x = e.clientX - state.zoom.startX;
      state.zoom.y = e.clientY - state.zoom.startY;
      clampZoomPan();
      applyZoom(false);
    }
    e.preventDefault();
  }

  function onLightboxPointerUp(e) {
    if (!state.zoom.pointers[e.pointerId]) return;
    delete state.zoom.pointers[e.pointerId];
    var ids = Object.keys(state.zoom.pointers);
    var wrap = state.lb && state.lb.media.querySelector('.lb-img-wrap');
    if (wrap && wrap.releasePointerCapture) { try { wrap.releasePointerCapture(e.pointerId); } catch (_) {} }
    if (ids.length) {
      var p = state.zoom.pointers[ids[0]];
      state.zoom.dragging = true;
      state.zoom.startX = p.x - state.zoom.x;
      state.zoom.startY = p.y - state.zoom.y;
    } else {
      state.zoom.dragging = false;
      state.zoom.pinchDist = 0;
      if (wrap) wrap.classList.remove('grabbing');
    }
  }

  function toggleInfo() {
    var lb = state.lb;
    if (!lb) return;
    if (IS_MOBILE()) {
      lb.infoPanel.classList.toggle('open');
      lb.infoBtn.classList.toggle('active', lb.infoPanel.classList.contains('open'));
    } else {
      lb.infoPanel.hidden = !lb.infoPanel.hidden;
      lb.infoBtn.classList.toggle('active', !lb.infoPanel.hidden);
    }
  }

  async function toggleFavorite() {
    var asset = currentLightboxAsset();
    if (!asset) return;
    var target = !asset.isFavorite;
    try {
      var updated = await api('/assets/' + encodeURIComponent(asset.id), { method: 'PUT', json: { isFavorite: target } });
      asset.isFavorite = updated && typeof updated.isFavorite === 'boolean' ? updated.isFavorite : target;
      state.lb.fav.classList.toggle('active', asset.isFavorite);
      syncTileFavorite(asset);
      toast(asset.isFavorite ? 'Added to favorites' : 'Removed from favorites', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  function syncTileFavorite(asset) {
    var tile = document.querySelector('.tile[data-id="' + asset.id + '"]');
    if (!tile) return;
    var thumb = tile.querySelector('.tile-thumb');
    if (!thumb) return;
    var badge = thumb.querySelector('.badge-fav');
    if (asset.isFavorite && !badge) {
      badge = el('span', 'badge badge-fav');
      badge.appendChild(icon('heart'));
      thumb.appendChild(badge);
    } else if (!asset.isFavorite && badge) {
      badge.remove();
    }
  }

  async function trashCurrent() {
    var asset = currentLightboxAsset();
    if (!asset) return;
    var ok = await confirmDialog('Move to trash?', 'You can restore this item from the trash for a while.', 'Move to trash', true);
    if (!ok) return;
    try {
      await api('/assets', { method: 'DELETE', json: { ids: [asset.id] } });
      removeAssetFromFeed(asset.id);
      closeLightbox();
      toast('Moved to trash', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  async function restoreCurrent() {
    var asset = currentLightboxAsset();
    if (!asset) return;
    try {
      if (state.feedMode === 'archive') {
        await api('/assets/' + encodeURIComponent(asset.id), { method: 'PUT', json: { visibility: 'timeline' } });
        removeAssetFromFeed(asset.id);
        closeLightbox();
        toast('Restored from archive', 'success');
        return;
      }
      await api('/trash/restore/assets', { method: 'POST', json: { ids: [asset.id] } });
      removeAssetFromFeed(asset.id);
      closeLightbox();
      toast('Restored to the timeline', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  async function removeCurrentFromAlbum() {
    var asset = currentLightboxAsset();
    if (!asset || !state.albumContext) return;
    try {
      await api('/albums/' + encodeURIComponent(state.albumContext.id) + '/assets', { method: 'DELETE', json: { ids: [asset.id] } });
      removeAssetFromFeed(asset.id);
      closeLightbox();
      toast('Removed from album', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  function openAddToAlbum() {
    var asset = currentLightboxAsset();
    if (!asset) return;
    openAlbumPicker([asset.id]);
  }

  async function openShareLink() {
    var asset = currentLightboxAsset();
    if (!asset) return;
    var payload = state.albumContext
      ? { type: 'ALBUM', albumId: state.albumContext.id }
      : { type: 'INDIVIDUAL', assetIds: [asset.id] };
    payload.allowDownload = true;
    payload.showExif = true;
    try {
      var link = await api('/shared-links', { method: 'POST', json: payload });
      showShareLink(link);
    } catch (err) { toast(err.message, 'error'); }
  }

  function showShareLink(link) {
    var key = link && (link.key || link) || '';
    var url = location.origin + '/share/' + encodeURIComponent(key);
    var m = openModal('Share link', { wide: true });
    m.body.appendChild(el('p', '', 'Anyone with this link can view the selection. It does not reveal your whole library.'));
    var row = el('div', 'share-url');
    var input = el('input', '');
    input.readOnly = true;
    input.value = url;
    var copy = iconButton('copy', 'Copy link', function () { copyText(url); });
    row.appendChild(input);
    row.appendChild(copy);
    m.body.appendChild(row);
    m.foot.appendChild(actionButton('Done', null, m.close, 'primary'));
  }

  function infoSection(title) {
    var section = el('div', 'info-section');
    if (title) section.appendChild(el('h4', '', title));
    return section;
  }

  function addInfoRows(section, rows) {
    rows.forEach(function (row) {
      if (row[1] === undefined || row[1] === null || row[1] === '' || row[1] === '—') return;
      var line = el('div', 'info-row');
      line.appendChild(el('span', 'info-key', row[0]));
      var value = el('span', 'info-val', String(row[1]));
      if (row[2]) value.classList.add('mono');
      line.appendChild(value);
      section.appendChild(line);
    });
  }

  function renderLightboxInfo(asset) {
    var lb = state.lb;
    if (!lb) return;
    var box = lb.infoBody;
    box.replaceChildren();

    var sharedHidden = shareHidesMetadata();
    if (sharedHidden) {
      box.appendChild(el('p', 'faint', 'The owner has hidden metadata for this shared link.'));
      return;
    }

    var ex = asset.exifInfo || {};
    var details = infoSection('Details');
    addInfoRows(details, [
      ['Type', asset.type === 'VIDEO' ? 'Video' : 'Photo'],
      ['Taken', formatDateTime(assetDate(asset))],
      ['Added', formatDateTime(asset.createdAt)],
      ['Dimensions', (asset.width || ex.exifImageWidth) && (asset.height || ex.exifImageHeight) ? (asset.width || ex.exifImageWidth) + ' × ' + (asset.height || ex.exifImageHeight) : ''],
      ['Size', ex.fileSizeInByte ? humanBytes(ex.fileSizeInByte) : ''],
      ['Duration', asset.type === 'VIDEO' && asset.duration ? formatDuration(asset.duration) : '']
    ]);
    box.appendChild(details);

    var cameraRows = [
      ['Camera', [ex.make, ex.model].filter(Boolean).join(' ')],
      ['Lens', ex.lensModel],
      ['Aperture', ex.fNumber ? 'f/' + ex.fNumber : ''],
      ['Shutter', ex.exposureTime ? ex.exposureTime + 's' : ''],
      ['ISO', ex.iso ? 'ISO ' + ex.iso : ''],
      ['Focal length', ex.focalLength ? ex.focalLength + ' mm' : '']
    ];
    if (cameraRows.some(function (r) { return r[1]; })) {
      var camera = infoSection('Camera');
      addInfoRows(camera, cameraRows);
      box.appendChild(camera);
    }

    var place = [ex.city, ex.state, ex.country].filter(Boolean).join(', ');
    var lat = Number(ex.latitude);
    var lon = Number(ex.longitude);
    var hasGPS = isFinite(lat) && isFinite(lon) && (lat !== 0 || lon !== 0);
    if (place || hasGPS) {
      var location = infoSection('Location');
      addInfoRows(location, [['Place', place], ['Coordinates', hasGPS ? lat.toFixed(5) + ', ' + lon.toFixed(5) : '']]);
      if (hasGPS) {
        var map = el('a', 'info-link');
        map.href = 'https://www.openstreetmap.org/?mlat=' + lat + '&mlon=' + lon + '#map=15/' + lat + '/' + lon;
        map.target = '_blank';
        map.rel = 'noopener noreferrer';
        map.appendChild(icon('link', 'icon-sm'));
        map.appendChild(el('span', '', 'Open in OpenStreetMap'));
        location.appendChild(map);
      }
      box.appendChild(location);
    }

    if (ex.description) {
      var description = infoSection('Description');
      description.appendChild(el('p', '', ex.description));
      box.appendChild(description);
    }

    var technical = infoSection('File');
    addInfoRows(technical, [
      ['Name', filenameOf(asset)],
      ['Checksum', asset.checksum || '', true],
      ['Asset ID', asset.id || '', true]
    ]);
    box.appendChild(technical);
  }

  /* ---------------- albums ---------------- */

  function albumsFrom(res) {
    if (Array.isArray(res)) return res;
    if (!res) return [];
    return res.albums || res.items || [];
  }

  /* Pins are optimistic: the toggle paints before the PATCH answers, so the
     grid re-sorts under the pointer. The map holds only ids the client changed
     and is cleared for an id when the host rejects the write. */
  function albumPinned(album) {
    if (!album) return false;
    if (Object.prototype.hasOwnProperty.call(state.albumPins, album.id)) {
      return state.albumPins[album.id];
    }
    return album.isPinned === true;
  }

  function sortAlbums(albums) {
    return albums.slice().sort(function (a, b) {
      return (albumPinned(b) ? 1 : 0) - (albumPinned(a) ? 1 : 0);
    });
  }

  function pinBadge() {
    var badge = el('span', 'album-pin');
    badge.title = 'Pinned';
    badge.setAttribute('role', 'img');
    badge.setAttribute('aria-label', 'Pinned album');
    badge.appendChild(icon('pin'));
    return badge;
  }

  function setPinButton(btn, pinned, noun) {
    if (!btn) return;
    var label = (pinned ? 'Unpin' : 'Pin') + (noun ? ' ' + noun : '');
    btn.classList.toggle('active', pinned);
    btn.setAttribute('aria-pressed', pinned ? 'true' : 'false');
    btn.title = label;
    btn.setAttribute('aria-label', label);
    var span = btn.querySelector('.btn-label');
    if (span) span.textContent = label;
  }

  async function toggleAlbumPin(album, btn, noun, rerender) {
    var next = !albumPinned(album);
    state.albumPins[album.id] = next;
    setPinButton(btn, next, noun);
    if (rerender) rerender();
    try {
      await api('/albums/' + encodeURIComponent(album.id), { method: 'PATCH', json: { isPinned: next } });
    } catch (err) {
      delete state.albumPins[album.id];
      setPinButton(btn, !next, noun);
      if (rerender) rerender();
      toast(err.message || 'Could not update the album pin', 'error');
    }
  }

  async function viewAlbums() {
    setActiveNav('albums');
    setHeader('Albums', 'Collections of photos and videos', [
      actionButton('New album', 'plus', function () { createAlbum(); }, 'primary')
    ]);
    var view = $('#view');
    view.replaceChildren(loadingBlock());
    try {
      var albums = albumsFrom(await api('/albums'));
      renderAlbumGrid(view, albums);
    } catch (err) {
      renderErrorState(view, err.message, 'Could not load albums');
    }
  }

  function renderAlbumGrid(view, albums) {
    view.replaceChildren();
    if (!albums.length) {
      var empty = el('div', 'empty');
      empty.appendChild(icon('albums'));
      empty.appendChild(el('h3', '', 'No albums yet'));
      empty.appendChild(el('p', '', 'Group trips, people and moments into albums you can share.'));
      empty.appendChild(actionButton('Create your first album', 'plus', function () { createAlbum(); }, 'primary'));
      view.appendChild(empty);
      return;
    }
    var grid = el('div', 'album-grid');
    sortAlbums(albums).forEach(function (album) {
      grid.appendChild(albumCell(album, function () { renderAlbumGrid(view, albums); }));
    });
    view.appendChild(grid);
  }

  /* The card has to stay a plain link, so the pin toggle is a sibling inside the
     cell instead of a button nested in the anchor. */
  function albumCell(album, rerender) {
    var pinned = albumPinned(album);
    var cell = el('div', 'album-cell' + (pinned ? ' is-pinned' : ''));
    var card = el('a', 'album-card');
    card.href = '/albums/' + encodeURIComponent(album.id);
    card.addEventListener('click', function (e) {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      navigate('/albums/' + encodeURIComponent(album.id));
    });
    var cover = el('div', 'album-cover');
    if (album.albumThumbnailAssetId) {
      var img = el('img', '');
      img.alt = '';
      img.loading = 'lazy';
      img.src = assetURL(album.albumThumbnailAssetId, 'thumbnail', 'thumbnail');
      img.addEventListener('error', function () {
        img.remove();
        cover.appendChild(icon('albums'));
      });
      cover.appendChild(img);
    } else {
      cover.appendChild(icon('albums'));
    }
    if (pinned) cover.appendChild(pinBadge());
    var info = el('div', 'album-info');
    info.appendChild(el('div', 'album-name', album.albumName || album.name || 'Untitled album'));
    info.appendChild(el('div', 'album-count', (album.assetCount || 0) + ' items'));
    card.appendChild(cover);
    card.appendChild(info);
    cell.appendChild(card);

    var pin = iconButton('pin', pinned ? 'Unpin album' : 'Pin album', function () {
      toggleAlbumPin(album, pin, 'album', rerender);
    }, 'pin-toggle' + (pinned ? ' active' : ''));
    pin.setAttribute('aria-pressed', pinned ? 'true' : 'false');
    cell.appendChild(pin);
    return cell;
  }

  async function createAlbum() {
    var name = await promptDialog('New album', 'Album name', '', 'Create');
    if (!name) return;
    try {
      var album = await api('/albums', { method: 'POST', json: { albumName: name, assetIds: [] } });
      toast('Album created', 'success');
      if (album && album.id) navigate('/albums/' + encodeURIComponent(album.id));
      else viewAlbums();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function viewAlbum(id) {
    setActiveNav('albums');
    setHeader('Album', 'Loading…');
    var view = $('#view');
    view.replaceChildren(loadingBlock());
    try {
      var album = await api('/albums/' + encodeURIComponent(id));
      album = album && typeof album === 'object' ? album : {};
      if (!album.id) album.id = id;
      var assets = Array.isArray(album.assets) ? album.assets : [];
      state.albumContext = { id: album.id, name: album.albumName || 'Album' };
      var pinBtn = actionButton(albumPinned(album) ? 'Unpin' : 'Pin', 'pin', function () {
        toggleAlbumPin(album, pinBtn, '', null);
      }, 'ghost');
      setPinButton(pinBtn, albumPinned(album), '');
      setHeader(album.albumName || 'Album', assets.length + ' item' + (assets.length === 1 ? '' : 's'), [
        actionButton('All albums', 'arrow-left', function () { navigate('/albums'); }, 'ghost'),
        pinBtn,
        selectToggleButton()
      ]);
      renderAssetCollection(view, assets, {
        emptyIcon: 'albums',
        emptyTitle: 'This album is empty',
        emptyText: 'Open any photo and use “Add to album” to fill it.'
      });
    } catch (err) {
      renderErrorState(view, err.message, 'Could not open album');
    }
  }

  function renderAssetCollection(view, assets, opts) {
    opts = opts || {};
    view.replaceChildren();
    var page = el('div', 'feed-page');
    var feed = el('div', 'feed');
    var empty = el('div', 'empty');
    empty.hidden = assets.length > 0;
    empty.appendChild(icon(opts.emptyIcon || 'photos'));
    empty.appendChild(el('h3', '', opts.emptyTitle || 'Nothing here'));
    empty.appendChild(el('p', '', opts.emptyText || ''));
    if (opts.emptyAction) empty.appendChild(opts.emptyAction);
    page.appendChild(feed);
    page.appendChild(empty);
    view.appendChild(page);

    state.feed = assets.slice();
    state.feedSeq++;
    state.feedEl = feed;
    state.feedSentinel = null;
    state.feedLoading = false;
    state.feedDone = true;
    state.emptyEl = empty;
    state.feedMode = opts.mode || 'album';
    appendAssetGroups(feed, state.feed);
    updateFeedEmpty();
  }

  /* ---------------- memories ---------------- */

  /* /api/memories answers two shapes: the synthesised ON_THIS_DAY groups keep
     their photos under data.assets, stored memories answer with assets. */
  function memoryAssets(memory) {
    if (!memory) return [];
    var list = Array.isArray(memory.assets) ? memory.assets
      : (memory.data && Array.isArray(memory.data.assets) ? memory.data.assets : []);
    return list.filter(function (asset) { return asset && asset.id; });
  }

  function memorySubtitle(memory) {
    if (memory.subtitle) return memory.subtitle;
    var date = parseDate(memory.memoryAt || memory.createdAt);
    if (!date) return '';
    try {
      return DAY_FMT.format(date) + (memory.type === 'ON_THIS_DAY' ? ' · on this day' : '');
    } catch (e) {
      return '';
    }
  }

  async function viewMemories() {
    setActiveNav('memories');
    setHeader('Memories', 'Moments from this day in earlier years');
    var view = $('#view');
    view.replaceChildren(loadingBlock());

    var memories;
    try {
      var res = await api('/memories');
      memories = Array.isArray(res) ? res : ((res && res.memories) || []);
    } catch (err) {
      renderErrorState(view, err.message, 'Could not load memories');
      return;
    }

    var groups = memories.map(function (memory) {
      return { memory: memory, assets: memoryAssets(memory) };
    }).filter(function (group) { return group.assets.length > 0; });

    view.replaceChildren();
    state.feedMode = 'memories';
    if (!groups.length) {
      var empty = el('div', 'empty');
      empty.appendChild(icon('memories'));
      empty.appendChild(el('h3', '', 'Nothing from this day yet'));
      empty.appendChild(el('p', '', 'Photos taken on this day in earlier years will appear here.'));
      view.appendChild(empty);
      return;
    }

    var page = el('div', 'memories-page');
    groups.forEach(function (group) {
      var assets = group.assets;
      var memory = group.memory;
      var section = el('section', 'memory');

      var head = el('div', 'memory-head');
      head.appendChild(el('h2', 'memory-title', memory.title || 'Memory'));
      var subtitle = memorySubtitle(memory);
      if (subtitle) head.appendChild(el('span', 'memory-sub', subtitle));
      section.appendChild(head);

      var grid = el('div', 'memory-grid');
      assets.forEach(function (asset) { grid.appendChild(buildTile(asset)); });
      section.appendChild(grid);

      // Tiles open the lightbox over their own memory, so the feed is swapped in
      // the capture phase — before the tile's own click handler runs.
      function focusMemory() { state.feed = assets.slice(); }
      section.addEventListener('click', focusMemory, true);
      section.addEventListener('keydown', focusMemory, true);

      page.appendChild(section);
    });
    view.appendChild(page);
  }

  /* ---------------- people ---------------- */

  function peopleFrom(res) {
    if (Array.isArray(res)) return res;
    if (!res) return [];
    return res.people || res.items || [];
  }

  function personThumbURL(person) {
    if (person && person.id) return API + '/people/' + encodeURIComponent(person.id) + '/thumbnail';
    var raw = (person && (person.thumbnailPath || person.faceAssetId)) || '';
    if (!raw) return '';
    var m = String(raw).match(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/i);
    var id = m ? m[0] : String(raw);
    return assetURL(id, 'thumbnail', 'thumbnail');
  }

  function peopleToggleLabel(unnamed) {
    return state.showUnnamed ? 'Hide unnamed' : 'Show unnamed (' + unnamed + ')';
  }

  function setButtonLabel(button, label) {
    var span = button.querySelector('.btn-label');
    if (span) span.textContent = label;
    else button.appendChild(el('span', 'btn-label', label));
    button.title = label;
    button.setAttribute('aria-label', label);
  }

  async function loadPeople(withHidden) {
    var key = withHidden ? 'hidden' : 'plain';
    if (state.peopleCache[key]) return state.peopleCache[key];
    var res = await api('/people' + (withHidden ? '?withHidden=true' : ''));
    // The list response carries the hidden count even when hidden people are
    // filtered out, so the toggle can label itself without a second request.
    var entry = {
      people: peopleFrom(res),
      hidden: res && typeof res.hidden === 'number' ? res.hidden : 0
    };
    state.peopleCache[key] = entry;
    return entry;
  }

  async function viewPeople() {
    setActiveNav('people');
    var view = $('#view');
    view.replaceChildren(loadingBlock());
    var loaded;
    try {
      loaded = await loadPeople(state.showHidden);
    } catch (err) {
      renderErrorState(view, err.message, 'Could not load people');
      return;
    }
    var people = loaded.people;
    state.people = people;
    var unnamed = people.filter(function (p) { return !(p.name && p.name.trim()); }).length;
    var unnamedToggle = actionButton(peopleToggleLabel(unnamed), 'people', function () {
      state.showUnnamed = !state.showUnnamed;
      setButtonLabel(unnamedToggle, peopleToggleLabel(unnamed));
      renderPeopleGrid(view, state.people);
    }, 'ghost');
    var hiddenToggle = actionButton(
      state.showHidden ? 'Hide hidden' : 'Show hidden (' + loaded.hidden + ')',
      state.showHidden ? 'eye-off' : 'eye',
      function () {
        state.showHidden = !state.showHidden;
        viewPeople();
      }, 'ghost');
    setHeader('People', 'Named faces imported from your library', [unnamedToggle, hiddenToggle]);
    renderPeopleGrid(view, people);
  }

  function renderPeopleGrid(view, people) {
    var shown = people.filter(function (p) {
      if (p.isHidden && !state.showHidden) return false;
      return state.showUnnamed || !!(p.name && p.name.trim());
    });
    view.replaceChildren();
    if (!shown.length) {
      var empty = el('div', 'empty');
      empty.appendChild(icon('people'));
      empty.appendChild(el('h3', '', 'No named people yet'));
      empty.appendChild(el('p', '', 'Named faces from your library will appear here.'));
      view.appendChild(empty);
      return;
    }
    var grid = el('div', 'people-grid');
    shown.forEach(function (person) {
      var card = el('a', 'person-card');
      card.href = '/people/' + encodeURIComponent(person.id);
      card.addEventListener('click', function (e) {
        if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        navigate('/people/' + encodeURIComponent(person.id));
      });
      var face = el('div', 'person-face');
      var thumb = personThumbURL(person);
      if (thumb) {
        var img = el('img', '');
        img.alt = '';
        img.loading = 'lazy';
        img.src = thumb;
        img.addEventListener('error', function () { img.remove(); face.appendChild(icon('people')); });
        face.appendChild(img);
      } else {
        face.appendChild(icon('people'));
      }
      card.appendChild(face);
      card.appendChild(el('div', 'person-name', person.name || 'Unnamed person'));
      if (person.isHidden) card.appendChild(el('div', 'person-hidden', 'Hidden'));
      if (person.assetCount) card.appendChild(el('div', 'person-count', person.assetCount + ' photos'));
      grid.appendChild(card);
    });
    view.appendChild(grid);
  }

  function personActions(person) {
    return [
      actionButton('Rename', 'admin', function () { renamePerson(person); }, 'ghost'),
      actionButton(person.isHidden ? 'Unhide' : 'Hide', person.isHidden ? 'eye' : 'eye-off', function () {
        togglePersonHidden(person);
      }, 'ghost'),
      actionButton('Merge into…', 'merge', function () { openMergePerson(person); }, 'ghost')
    ];
  }

  function renderPersonHeader(person) {
    setHeader(
      person.name || 'Unnamed person',
      person.isHidden ? 'Hidden · photos of this person' : 'Photos of this person',
      personActions(person));
  }

  async function viewPerson(id) {
    setActiveNav('people');
    var person = state.people.find(function (p) { return p.id === id; });
    if (!person) {
      try {
        var res = await api('/people/' + encodeURIComponent(id));
        person = res && (res.person || res);
      } catch (err) {
        setHeader('Person', '');
        renderErrorState($('#view'), err.message, 'Could not open person');
        return;
      }
    }
    if (!person || !person.id) person = Object.assign({ id: id }, person || {});
    renderFeedView({
      nav: 'people',
      title: person.name || 'Unnamed person',
      subtitle: person.isHidden ? 'Hidden · photos of this person' : 'Photos of this person',
      mode: 'person',
      params: { personIds: [id] },
      actions: personActions(person),
      emptyIcon: 'people',
      emptyTitle: 'No photos found',
      emptyText: 'This person has no photos in the timeline yet.'
    });
  }

  async function togglePersonHidden(person) {
    var target = !person.isHidden;
    try {
      var updated = await api('/people/' + encodeURIComponent(person.id), { method: 'PUT', json: { isHidden: target } });
      person.isHidden = updated && typeof updated.isHidden === 'boolean' ? updated.isHidden : target;
      state.peopleCache = {};
      state.people = state.people.map(function (p) {
        return p.id === person.id ? Object.assign({}, p, { isHidden: person.isHidden }) : p;
      });
      if (location.pathname.indexOf('/people/') === 0) renderPersonHeader(person);
      toast(person.isHidden ? 'Person hidden' : 'Person visible again', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  function openMergePerson(person) {
    var m = openModal('Merge person');
    m.body.appendChild(el('p', '', 'Pick the person to keep. “' + (person.name || 'Unnamed person') +
      '” merges into them, and every photo of both ends up under the surviving name.'));
    var field = el('div', 'search-field');
    field.appendChild(icon('search'));
    var input = el('input', 'input');
    input.type = 'search';
    input.placeholder = 'Search people…';
    input.autocomplete = 'off';
    input.setAttribute('aria-label', 'Search people to merge into');
    field.appendChild(input);
    m.body.appendChild(field);
    var listWrap = el('div', 'modal-list');
    listWrap.appendChild(loadingBlock());
    m.body.appendChild(listWrap);
    m.foot.appendChild(actionButton('Cancel', null, m.close, 'ghost'));

    var timer = null;
    var seq = 0;
    renderTargets();

    input.addEventListener('input', function () {
      if (timer) clearTimeout(timer);
      timer = setTimeout(renderTargets, 220);
    });

    async function renderTargets() {
      var query = input.value.trim();
      var mine = ++seq;
      try {
        var list = peopleFrom(await api(query
          ? '/search/person?name=' + encodeURIComponent(query) + '&withHidden=true'
          : '/people?size=200&withHidden=true'));
        if (mine !== seq) return;
        var others = list.filter(function (p) { return p.id !== person.id; });
        listWrap.replaceChildren();
        if (!others.length) {
          listWrap.appendChild(el('p', 'faint', query ? 'No people match that name.' : 'No other people yet.'));
          return;
        }
        others.forEach(function (target) {
          var item = el('button', 'modal-list-item');
          item.type = 'button';
          var face = el('div', 'album-cover');
          var thumb = personThumbURL(target);
          if (thumb) {
            var img = el('img', '');
            img.alt = '';
            img.loading = 'lazy';
            img.src = thumb;
            face.appendChild(img);
          } else {
            face.appendChild(icon('people'));
          }
          item.appendChild(face);
          item.appendChild(el('strong', '', target.name || 'Unnamed person'));
          item.appendChild(el('span', '', target.assetCount ? target.assetCount + ' photos' : ''));
          item.addEventListener('click', function () { mergeInto(person, target, item, m); });
          listWrap.appendChild(item);
        });
      } catch (err) {
        if (mine !== seq) return;
        listWrap.replaceChildren(el('p', 'faint', err.message));
      }
    }
  }

  async function mergeInto(person, target, button, modal) {
    var ok = await confirmDialog('Merge people?',
      'Merge ' + (person.name || 'Unnamed person') + ' into ' + (target.name || 'Unnamed person') + '?',
      'Merge', true);
    if (!ok) return;
    button.disabled = true;
    try {
      await api('/people/' + encodeURIComponent(target.id) + '/merge', { method: 'POST', json: { ids: [person.id] } });
      state.peopleCache = {};
      state.people = state.people.filter(function (p) { return p.id !== person.id; });
      modal.close();
      toast('Merged into ' + (target.name || 'Unnamed person'), 'success');
      navigate('/people/' + encodeURIComponent(target.id));
    } catch (err) {
      button.disabled = false;
      toast(err.message, 'error');
    }
  }

  async function renamePerson(person) {
    var name = await promptDialog('Rename person', 'Name', person.name || '', 'Save');
    if (!name) return;
    try {
      await api('/people/' + encodeURIComponent(person.id), { method: 'PUT', json: { name: name } });
      person.name = name;
      state.peopleCache = {};
      state.people = state.people.map(function (p) {
        return p.id === person.id ? Object.assign({}, p, { name: name }) : p;
      });
      if (location.pathname.indexOf('/people/') === 0) renderPersonHeader(person);
      toast('Person renamed', 'success');
    } catch (err) { toast(err.message, 'error'); }
  }

  /* ---------------- search ---------------- */

  /* /api/search/explore answers {value, data} per place and usually omits a
     count, so the badge is optional: only a positive, finite number is shown and
     anything else (absent, null, "", "0", NaN) collapses to no badge at all. */
  function exploreCount(item) {
    if (!item || typeof item !== 'object') return 0;
    var n = Number(item.count);
    if (!isFinite(n) || n <= 0) return 0;
    return Math.floor(n);
  }

  function normalizeExplore(value) {
    if (!value) return [];
    if (Array.isArray(value)) {
      return value.map(function (item) {
        if (typeof item === 'string') return { value: item, count: 0 };
        if (!item || typeof item !== 'object') return { value: '', count: 0 };
        return { value: item.value || item.name || '', count: exploreCount(item) };
      }).filter(function (item) { return item.value; });
    }
    if (Array.isArray(value.items)) return normalizeExplore(value.items);
    return [];
  }

  /* /api/search/explore answers Immich's grouped shape
     ([{fieldName: "exifInfo.city", items: [{value, data}]}]). The older object
     shape (data.city, data.country, data.state) is still accepted. */
  var EXPLORE_FIELDS = [
    ['Cities', 'exifInfo.city'],
    ['Countries', 'exifInfo.country'],
    ['States', 'exifInfo.state']
  ];

  function exploreGroups(data) {
    var byField = {};
    if (Array.isArray(data)) {
      data.forEach(function (group) {
        if (!group || !group.fieldName) return;
        byField[group.fieldName] = normalizeExplore(group.items);
      });
    } else if (data && typeof data === 'object') {
      byField['exifInfo.city'] = normalizeExplore(data.city);
      byField['exifInfo.country'] = normalizeExplore(data.country);
      byField['exifInfo.state'] = normalizeExplore(data.state);
    }
    return EXPLORE_FIELDS.map(function (pair) {
      return [pair[0], byField[pair[1]] || []];
    });
  }

  function viewSearch() {
    setActiveNav('search');
    setHeader('Places & Search', 'Search by place, camera, person or description', [selectToggleButton()]);
    var view = $('#view');
    view.replaceChildren();

    var panel = el('div', 'search-panel');
    var mode = 'smart';
    var lastExtra = null;

    var modeRow = el('div', 'search-modes');
    var toggle = el('div', 'mode-toggle');
    var smartBtn = el('button', 'mode-item', 'Smart');
    var metaBtn = el('button', 'mode-item', 'Metadata');
    smartBtn.type = 'button';
    metaBtn.type = 'button';
    toggle.appendChild(smartBtn);
    toggle.appendChild(metaBtn);
    var modeHint = el('span', 'mode-hint', '');
    modeRow.appendChild(toggle);
    modeRow.appendChild(modeHint);
    panel.appendChild(modeRow);

    var field = el('div', 'search-field');
    field.appendChild(icon('search'));
    var input = el('input', 'input');
    input.type = 'search';
    input.id = 'search-input';
    input.placeholder = 'Try “Paris”, “beach”, “Sony”…';
    input.autocomplete = 'off';
    input.setAttribute('aria-label', 'Search your library');
    field.appendChild(input);
    panel.appendChild(field);
    var chipGroups = el('div', 'chip-groups');
    panel.appendChild(chipGroups);
    view.appendChild(panel);

    var page = el('div', 'feed-page');
    var feed = el('div', 'feed');
    var sentinel = el('div', 'feed-sentinel');
    sentinel.hidden = true;
    sentinel.appendChild(el('span', 'spinner'));
    var empty = el('div', 'empty');
    empty.hidden = true;
    empty.appendChild(icon('search'));
    empty.appendChild(el('h3', '', 'No matches'));
    empty.appendChild(el('p', '', 'Try a city, country, camera model or a word from the description.'));
    page.appendChild(feed);
    page.appendChild(sentinel);
    page.appendChild(empty);
    view.appendChild(page);

    state.feedEl = feed;
    state.feedSentinel = sentinel;
    state.emptyEl = empty;
    state.feedMode = 'search';
    state.feedDone = true;
    feedObserverStart();

    function setMode(next, rerun) {
      mode = next;
      smartBtn.classList.toggle('on', mode === 'smart');
      metaBtn.classList.toggle('on', mode === 'metadata');
      modeHint.textContent = mode === 'smart' ? 'Describe what you remember' : 'Match place, camera and file name';
      if (rerun) runSearch(input.value);
    }

    function runSearch(query, extra) {
      if (extra !== undefined) lastExtra = extra || null;
      if (state.searchTimer) { clearTimeout(state.searchTimer); state.searchTimer = null; }
      query = (query || '').trim();
      var params = Object.assign({}, lastExtra || {});
      if (!params.city && query) params.query = query;

      if (!params.query && !params.city) {
        state.feedSeq++;
        state.feed = [];
        state.feedDone = true;
        state.feedLoading = false;
        feed.replaceChildren();
        sentinel.hidden = true;
        empty.hidden = true;
        return;
      }

      state.feedEl = feed;
      state.feedSentinel = sentinel;
      state.emptyEl = empty;
      startFeed(feed, params);
      state.feedPath = mode === 'smart' ? '/search/smart' : '/search/metadata';
      sentinel.hidden = false;
      empty.hidden = true;
      loadFeedPage();
    }

    setMode('smart', false);

    input.addEventListener('input', function () {
      if (state.searchTimer) clearTimeout(state.searchTimer);
      state.searchTimer = setTimeout(function () { runSearch(input.value, null); }, 280);
    });
    input.addEventListener('keydown', function (e) {
      if (e.key === 'Enter') {
        e.preventDefault();
        if (state.searchTimer) clearTimeout(state.searchTimer);
        runSearch(input.value, null);
      }
    });

    smartBtn.addEventListener('click', function () { if (mode !== 'smart') setMode('smart', true); });
    metaBtn.addEventListener('click', function () { if (mode !== 'metadata') setMode('metadata', true); });

    api('/search/explore').then(function (data) {
      chipGroups.replaceChildren();
      var groups = exploreGroups(data);
      groups.forEach(function (group) {
        if (!group[1].length) return;
        var wrap = el('div', 'chip-group');
        wrap.appendChild(el('div', 'chip-label', group[0]));
        var row = el('div', 'chip-row');
        group[1].slice(0, 24).forEach(function (entry) {
          var chip = el('button', 'chip');
          chip.type = 'button';
          chip.appendChild(document.createTextNode(entry.value));
          if (entry.count > 0) chip.appendChild(el('span', 'chip-count', String(entry.count)));
          chip.addEventListener('click', function () {
            input.value = entry.value;
            setMode('metadata', false);
            runSearch('', { city: entry.value });
          });
          row.appendChild(chip);
        });
        wrap.appendChild(row);
        chipGroups.appendChild(wrap);
      });
      if (!chipGroups.children.length) {
        chipGroups.appendChild(el('p', 'faint', 'Places will appear here once your library has GPS or city metadata.'));
      }
    }).catch(function () {
      chipGroups.replaceChildren(el('p', 'faint', 'Place suggestions are unavailable right now.'));
    });

    setTimeout(function () { input.focus(); }, 60);
  }

  /* ---------------- upload ---------------- */

  function viewUpload() {
    setActiveNav('upload');
    setHeader('Upload', 'Send photos and videos straight to the WebDAV host');
    var view = $('#view');
    view.replaceChildren();

    var page = el('div', 'upload-page');
    var drop = el('div', 'dropzone');
    drop.tabIndex = 0;
    drop.setAttribute('role', 'button');
    drop.setAttribute('aria-label', 'Choose photos or videos to upload');
    drop.appendChild(icon('upload'));
    drop.appendChild(el('h3', '', 'Drop photos & videos here'));
    drop.appendChild(el('p', '', 'Originals stream directly to the WebDAV host. Deduplicated by SHA-1, with EXIF and ThumbHash extracted in pure Go.'));
    var choose = actionButton('Choose files', 'image', function (e) { e.stopPropagation(); fileInput.click(); }, 'primary');
    drop.appendChild(choose);
    var fileInput = el('input', '');
    fileInput.type = 'file';
    fileInput.multiple = true;
    fileInput.accept = 'image/*,video/*';
    drop.appendChild(fileInput);
    page.appendChild(drop);

    var progressWrap = el('div', 'upload-progress');
    progressWrap.hidden = true;
    var progress = el('div', 'progress');
    var bar = el('div', 'progress-bar');
    progress.appendChild(bar);
    var progressText = el('span', '', '0%');
    progressWrap.appendChild(progress);
    progressWrap.appendChild(progressText);
    page.appendChild(progressWrap);

    var list = el('div', 'upload-list');
    page.appendChild(list);
    view.appendChild(page);

    drop.addEventListener('click', function () { if (!state.uploading) fileInput.click(); });
    drop.addEventListener('keydown', function (e) {
      if ((e.key === 'Enter' || e.key === ' ') && !state.uploading) { e.preventDefault(); fileInput.click(); }
    });
    ['dragenter', 'dragover'].forEach(function (name) {
      drop.addEventListener(name, function (e) {
        e.preventDefault();
        if (!state.uploading) drop.classList.add('dragover');
      });
    });
    ['dragleave', 'drop'].forEach(function (name) {
      drop.addEventListener(name, function (e) {
        e.preventDefault();
        drop.classList.remove('dragover');
      });
    });
    drop.addEventListener('drop', function (e) {
      if (state.uploading) { toast('An upload is already in progress', 'info'); return; }
      uploadFiles(e.dataTransfer && e.dataTransfer.files);
    });
    fileInput.addEventListener('change', function () {
      uploadFiles(fileInput.files);
      fileInput.value = '';
    });

    async function uploadFiles(fileList) {
      if (!fileList || !fileList.length) return;
      if (state.uploading) { toast('An upload is already in progress', 'info'); return; }
      var files = Array.prototype.slice.call(fileList).filter(function (f) {
        return /^image\//.test(f.type) || /^video\//.test(f.type) || /\.(jpe?g|png|gif|webp|heic|heif|avif|tiff?|bmp|mp4|mov|m4v|webm|mkv|avi|3gp)$/i.test(f.name);
      });
      if (!files.length) { toast('No supported photos or videos found', 'error'); return; }

      state.uploading = true;
      progressWrap.hidden = false;
      list.replaceChildren();
      var uploaded = 0;
      var duplicates = 0;
      var failed = 0;

      for (var i = 0; i < files.length; i++) {
        var file = files[i];
        var row = el('div', 'upload-item');
        row.appendChild(icon(/^video\//.test(file.type) ? 'video' : 'image'));
        row.appendChild(el('span', 'name', file.name));
        var status = el('span', 'status', 'Uploading…');
        row.appendChild(status);
        list.appendChild(row);

        try {
          await uploadOne(file, function (fraction) {
            var overall = ((i + fraction) / files.length) * 100;
            bar.style.width = overall.toFixed(1) + '%';
            progressText.textContent = Math.round(overall) + '%';
          });
          uploaded++;
          status.textContent = 'Uploaded';
          row.classList.add('done');
        } catch (err) {
          if (err && err.duplicate) {
            duplicates++;
            status.textContent = 'Duplicate — already in library';
            row.classList.add('dup');
          } else {
            failed++;
            status.textContent = err && err.message ? err.message : 'Upload failed';
            row.classList.add('fail');
          }
        }
        var complete = ((i + 1) / files.length) * 100;
        bar.style.width = complete.toFixed(1) + '%';
        progressText.textContent = Math.round(complete) + '%';
      }

      state.uploading = false;
      var summary = [];
      if (uploaded) summary.push(uploaded + ' uploaded');
      if (duplicates) summary.push(duplicates + ' duplicate' + (duplicates === 1 ? '' : 's'));
      if (failed) summary.push(failed + ' failed');
      if (!summary.length) summary.push('Nothing processed');
      toast(summary.join(' · '), failed ? 'error' : 'success');
      progressWrap.hidden = true;
      bar.style.width = '0';
      progressText.textContent = '0%';
    }
  }

  function uploadOne(file, onProgress) {
    return new Promise(function (resolve, reject) {
      var xhr = new XMLHttpRequest();
      xhr.open('POST', API + '/assets');
      if (state.token) xhr.setRequestHeader('Authorization', 'Bearer ' + state.token);
      xhr.upload.onprogress = function (e) {
        if (e.lengthComputable && e.total) onProgress(e.loaded / e.total);
      };
      xhr.onload = function () {
        var data = null;
        try { data = xhr.responseText ? JSON.parse(xhr.responseText) : null; } catch (e) { data = null; }
        if (xhr.status >= 200 && xhr.status < 300) {
          var item = Array.isArray(data) ? data[0] : (data && (data.status ? data : (data.results && data.results[0])));
          var uploadStatus = item && item.status;
          if (uploadStatus === 'duplicate') {
            var dup = new Error('duplicate');
            dup.duplicate = true;
            reject(dup);
            return;
          }
          resolve(item);
          return;
        }
        var message = (data && (data.message || data.error)) || ('Upload failed (' + xhr.status + ')');
        if (xhr.status === 409 && /duplicate/i.test(message)) {
          var conflict = new Error('duplicate');
          conflict.duplicate = true;
          reject(conflict);
          return;
        }
        reject(new ApiError(message, xhr.status));
      };
      xhr.onerror = function () { reject(new ApiError('Upload failed: network error', 0)); };
      xhr.ontimeout = function () { reject(new ApiError('Upload timed out', 0)); };

      var fd = new FormData();
      fd.append('assetData', file, file.name);
      fd.append('deviceAssetId', 'web-' + file.name + '-' + file.size + '-' + (file.lastModified || 0));
      fd.append('deviceId', deviceId());
      fd.append('fileCreatedAt', new Date(file.lastModified || Date.now()).toISOString());
      fd.append('fileModifiedAt', new Date(file.lastModified || Date.now()).toISOString());
      xhr.send(fd);
    });
  }

  /* ---------------- admin ---------------- */

  function pick(obj, keys, fallback) {
    if (!obj) return fallback;
    for (var i = 0; i < keys.length; i++) {
      var v = obj[keys[i]];
      if (v !== undefined && v !== null) return v;
    }
    return fallback;
  }

  function statCard(label) {
    var card = el('div', 'stat-card');
    var value = el('div', 'stat-value', '—');
    var caption = el('div', 'stat-label', label);
    card.appendChild(value);
    card.appendChild(caption);
    return { card: card, value: value };
  }

  async function viewAdmin() {
    setActiveNav('admin');
    if (!state.user || !state.user.isAdmin) {
      setHeader('Admin', 'Administrator access required');
      var denied = $('#view');
      denied.replaceChildren();
      var empty = el('div', 'empty');
      empty.appendChild(icon('shield'));
      empty.appendChild(el('h3', '', 'Admins only'));
      empty.appendChild(el('p', '', 'Sign in with an administrator account to manage Stainich.'));
      denied.appendChild(empty);
      return;
    }

    setHeader('Admin', 'Library health, backups and the mobile app');
    var view = $('#view');
    view.replaceChildren();

    var page = el('div', 'admin-page');
    var statsGrid = el('div', 'stat-grid');
    var photosCard = statCard('Photos');
    var videosCard = statCard('Videos');
    var storageCard = statCard('Library size');
    var heapCard = statCard('Go heap');
    var sysCard = statCard('Go sys');
    var goroutinesCard = statCard('Goroutines');
    statsGrid.appendChild(photosCard.card);
    statsGrid.appendChild(videosCard.card);
    statsGrid.appendChild(storageCard.card);
    statsGrid.appendChild(heapCard.card);
    statsGrid.appendChild(sysCard.card);
    statsGrid.appendChild(goroutinesCard.card);
    page.appendChild(statsGrid);

    var grid = el('div', 'admin-grid');

    /* scan */
    var scanPanel = el('div', 'panel');
    var scanHead = el('div', 'panel-head');
    scanHead.appendChild(icon('refresh'));
    scanHead.appendChild(el('div', 'panel-title', 'WebDAV libraries'));
    scanPanel.appendChild(scanHead);
    var scanLine = el('div', 'scan-line');
    var scanDot = el('span', 'dot');
    var scanLabel = el('span', '', 'Checking…');
    scanLine.appendChild(scanDot);
    scanLine.appendChild(scanLabel);
    scanPanel.appendChild(scanLine);
    var scanKv = el('div', '');
    scanPanel.appendChild(scanKv);
    var scanActions = el('div', 'admin-actions');
    var scanBtn = actionButton('Scan WebDAV libraries', 'refresh', async function () {
      scanBtn.disabled = true;
      try {
        await api('/stainich/scan', { method: 'POST' });
        toast('Scan started', 'success');
        await refreshScan();
      } catch (err) {
        scanBtn.disabled = false;
        toast(err.message, 'error');
      }
    }, 'primary');
    scanActions.appendChild(scanBtn);
    scanPanel.appendChild(scanActions);
    grid.appendChild(scanPanel);

    /* backup */
    var backupPanel = el('div', 'panel');
    var backupHead = el('div', 'panel-head');
    backupHead.appendChild(icon('database'));
    backupHead.appendChild(el('div', 'panel-title', 'Backup'));
    backupPanel.appendChild(backupHead);
    backupPanel.appendChild(el('p', 'panel-note', 'Streams a compressed SQLite snapshot to the configured WebDAV path. Originals stay on the WebDAV host.'));
    var backupStatus = el('div', 'kv');
    backupStatus.appendChild(el('span', '', 'Destination'));
    backupStatus.appendChild(el('span', '', 'backup_nas_path'));
    backupPanel.appendChild(backupStatus);
    var backupActions = el('div', 'admin-actions');
    var backupBtn = actionButton('Backup SQLite to WebDAV', 'database', async function () {
      backupBtn.disabled = true;
      var label = backupBtn.querySelector('.btn-label');
      var original = label ? label.textContent : 'Backup SQLite to WebDAV';
      if (label) label.textContent = 'Backing up…';
      var iconEl = backupBtn.querySelector('.icon');
      if (iconEl) iconEl.replaceWith(el('span', 'spinner'));
      try {
        var res = await api('/stainich/backup', { method: 'POST' });
        var text = res && (res.path || res.file || res.message) ? (res.path || res.file || res.message) : 'Backup complete';
        if (res && res.bytes) text += ' · ' + humanBytes(res.bytes);
        toast(text, 'success');
      } catch (err) { toast(err.message, 'error'); }
      backupBtn.disabled = false;
      backupBtn.replaceChildren(icon('database'), el('span', 'btn-label', original));
    }, '');
    backupActions.appendChild(backupBtn);
    backupPanel.appendChild(backupActions);
    grid.appendChild(backupPanel);

    /* api keys */
    var keysPanel = el('div', 'panel');
    var keysHead = el('div', 'panel-head');
    keysHead.appendChild(icon('key'));
    keysHead.appendChild(el('div', 'panel-title', 'API keys'));
    keysPanel.appendChild(keysHead);
    keysPanel.appendChild(el('p', 'panel-note', 'Use keys for scripts and integrations. Keys are hashed in SQLite.'));
    var keyList = el('div', '');
    keysPanel.appendChild(keyList);
    var keyForm = el('div', 'admin-actions');
    var keyName = el('input', 'input');
    keyName.placeholder = 'Key name';
    keyName.style.maxWidth = '170px';
    keyName.style.height = '32px';
    keyName.setAttribute('aria-label', 'New API key name');
    var keyAdd = actionButton('Create key', 'plus', async function () {
      var name = keyName.value.trim();
      if (!name) { keyName.focus(); return; }
      keyAdd.disabled = true;
      try {
        var res = await api('/api-keys', { method: 'POST', json: { name: name, permissions: ['all'] } });
        var secret = res && (res.secret || res.key || (res.apiKey && res.apiKey.key));
        keyName.value = '';
        await loadKeys();
        if (secret) showSecret(secret);
        else toast('API key created', 'success');
      } catch (err) { toast(err.message, 'error'); }
      keyAdd.disabled = false;
    }, 'primary');
    keyForm.appendChild(keyName);
    keyForm.appendChild(keyAdd);
    keysPanel.appendChild(keyForm);
    grid.appendChild(keysPanel);

    /* mobile app */
    var mobilePanel = el('div', 'panel');
    var mobileHead = el('div', 'panel-head');
    mobileHead.appendChild(icon('photos'));
    mobileHead.appendChild(el('div', 'panel-title', 'Immich mobile app'));
    mobileHead.appendChild(el('span', 'info-badge', 'v3.4.2'));
    mobilePanel.appendChild(mobileHead);
    var steps = el('ol', 'steps');
    steps.appendChild(el('li', '', 'Install Immich v3.4.2 on iOS or Android.'));
    var step2 = el('li', '', 'Server URL: ');
    step2.appendChild(el('code', '', location.origin));
    steps.appendChild(step2);
    steps.appendChild(el('li', '', 'Sign in with your Stainich email and password. Stainich accepts Immich bcrypt hashes directly.'));
    steps.appendChild(el('li', '', 'The first sync pulls your timeline. Uploads stream straight to the WebDAV host with zero hairpin traffic.'));
    mobilePanel.appendChild(steps);
    var serverRow = codeBlock(location.origin);
    serverRow.style.marginTop = '12px';
    mobilePanel.appendChild(serverRow);
    grid.appendChild(mobilePanel);

    page.appendChild(grid);
    view.appendChild(page);

    function renderStats(data) {
      var db = (data && (data.database || data.db || data.library || data.stats)) || data || {};
      var runtime = (data && (data.runtime || data.go || data.memory)) || data || {};
      var usage = pick(db, ['usageBytes', 'totalBytes', 'storageBytes', 'usedBytes', 'usage'], null);
      if (usage === null) {
        var pb = Number(pick(db, ['photoBytes'], 0)) || 0;
        var vb = Number(pick(db, ['videoBytes'], 0)) || 0;
        usage = pb + vb;
      }
      photosCard.value.textContent = String(pick(db, ['photos', 'photoCount', 'images'], '—'));
      videosCard.value.textContent = String(pick(db, ['videos', 'videoCount'], '—'));
      storageCard.value.textContent = humanBytes(usage);
      heapCard.value.textContent = humanBytes(pick(runtime, ['heapAllocBytes', 'heapAlloc', 'heapBytes'], 0));
      sysCard.value.textContent = humanBytes(pick(runtime, ['sysBytes', 'heapSysBytes', 'sys'], 0));
      goroutinesCard.value.textContent = String(pick(runtime, ['goroutines', 'numGoroutine'], '—'));
    }

    function renderScan(status) {
      var running = !!(status && status.running);
      scanDot.className = 'dot' + (running ? ' live' : (status && status.errors ? ' error' : ''));
      scanLabel.textContent = running ? 'Scanning WebDAV…' : 'Idle';
      scanBtn.disabled = running;
      scanKv.replaceChildren();
      if (!status) return;
      [
        ['Files scanned', status.scannedFiles],
        ['Added assets', status.addedAssets],
        ['Unchanged', status.skippedUnchanged],
        ['Encoded mapped', status.encodedMapped],
        ['Errors', status.errors],
        ['Last scan', formatMaybeDateTime(status.lastFinish, '—')]
      ].forEach(function (row) {
        var line = el('div', 'kv');
        line.appendChild(el('span', '', row[0]));
        line.appendChild(el('span', '', String(row[1] === undefined || row[1] === null || row[1] === '' ? '—' : row[1])));
        scanKv.appendChild(line);
      });
      if (status.lastError) {
        var errorLine = el('p', 'panel-note', status.lastError);
        errorLine.style.color = '#fb7185';
        scanKv.appendChild(errorLine);
      }
    }

    async function refreshStats() {
      try {
        renderStats(await api('/stainich/stats'));
      } catch (e) { /* keep last values */ }
    }

    async function refreshScan() {
      try { renderScan(await api('/stainich/scan')); } catch (e) { /* keep last values */ }
    }

    async function loadKeys() {
      try {
        var res = await api('/api-keys');
        var keys = Array.isArray(res) ? res : (res.apiKeys || res.items || []);
        keyList.replaceChildren();
        if (!keys.length) {
          keyList.appendChild(el('p', 'faint', 'No API keys yet.'));
          return;
        }
        keys.forEach(function (key) {
          var row = el('div', 'key-row');
          var name = el('div', 'key-name');
          name.appendChild(el('strong', '', key.name || 'API key'));
          name.appendChild(el('span', '', 'Created ' + formatDateTime(key.createdAt)));
          row.appendChild(name);
          var del = iconButton('trash', 'Delete key', async function () {
            var ok = await confirmDialog('Delete API key?', 'Applications using “' + (key.name || 'this key') + '” will stop working immediately.', 'Delete', true);
            if (!ok) return;
            try {
              await api('/api-keys/' + encodeURIComponent(key.id), { method: 'DELETE' });
              toast('API key deleted', 'success');
              loadKeys();
            } catch (err) { toast(err.message, 'error'); }
          });
          row.appendChild(del);
          keyList.appendChild(row);
        });
      } catch (err) {
        keyList.replaceChildren(el('p', 'faint', err.message));
      }
    }

    refreshStats();
    refreshScan();
    loadKeys();
    state.adminTimer = setInterval(function () {
      refreshStats();
      refreshScan();
    }, 5000);
  }

  /* ---------------- shared link ---------------- */

  function isSharePath() {
    return location.pathname === '/share' || location.pathname.indexOf('/share/') === 0;
  }

  /* An ALBUM shared link keeps the photos on link.album.assets; link.assets is
     only the link's own asset list and stays an empty array for that type. It is
     truthy all the same, so `link.assets || link.album.assets` never reached the
     album and every shared album rendered "Nothing shared yet". */
  function shareAssets(link) {
    if (!link) return [];
    var albumAssets = link.album && Array.isArray(link.album.assets) ? link.album.assets : null;
    if (link.type === 'ALBUM' && albumAssets) return albumAssets;
    if (Array.isArray(link.assets) && link.assets.length) return link.assets;
    return albumAssets || [];
  }

  async function renderSharePage() {
    var parts = location.pathname.split('/').filter(Boolean);
    var key = parts.length > 1 ? decodeURIComponent(parts[1]) : '';
    state.sharedKey = key;
    state.sharePassword = '';
    state.shellBuilt = false;

    var app = $('#app');
    app.className = 'share-page';
    state.albumContext = null;
    if (!key) {
      renderShareError('This share link is missing its key.');
      return;
    }

    renderShareLoading();

    try {
      var link = await api('/shared-links/me?key=' + encodeURIComponent(key));
      openShareLink(link);
    } catch (err) {
      // A protected link answers 401 even though the key is valid, so it is the
      // password prompt — not "link unavailable" — that the visitor has to see.
      if (err && err.status === 401 && key) {
        renderShareUnlock(key, '');
        return;
      }
      renderShareError(err.message || 'This share link is not available.');
    }
  }

  function renderShareLoading() {
    var app = $('#app');
    app.className = 'share-page';
    app.replaceChildren();
    var loading = el('div', 'share-locked');
    loading.appendChild(el('span', 'spinner'));
    loading.appendChild(el('p', '', 'Opening shared library…'));
    app.appendChild(loading);
  }

  function openShareLink(link) {
    state.sharedLink = link || {};
    renderShareContent(state.sharedLink, shareAssets(state.sharedLink));
  }

  /* renderShareUnlock is the password gate: POST /shared-links/login exchanges
     the key and password for the link payload, which is exactly what the share
     view needs, and the password is then repeated on every asset request. */
  function renderShareUnlock(key, message) {
    var app = $('#app');
    app.className = 'share-page';
    app.replaceChildren();

    var box = el('div', 'share-locked');
    var mark = el('div', 'brand-mark');
    mark.appendChild(icon('photos'));
    box.appendChild(mark);
    box.appendChild(el('h1', '', 'This link is password protected'));
    box.appendChild(el('p', '', 'Enter the password the owner shared with you.'));

    var form = el('form', 'share-unlock');
    var field = el('div', 'field');
    var label = el('label', '', 'Password');
    label.htmlFor = 'share-password';
    var input = el('input', 'input');
    input.type = 'password';
    input.id = 'share-password';
    input.name = 'password';
    input.autocomplete = 'current-password';
    input.required = true;
    field.appendChild(label);
    field.appendChild(input);
    form.appendChild(field);

    var error = el('p', 'share-error', message || '');
    error.hidden = !message;
    error.setAttribute('role', 'status');
    form.appendChild(error);

    var busy = false;
    var unlock = actionButton('Unlock', 'key', function () { submit(); }, 'primary');
    form.appendChild(unlock);
    form.addEventListener('submit', function (e) {
      e.preventDefault();
      submit();
    });
    box.appendChild(form);
    app.appendChild(box);

    async function submit() {
      var password = input.value;
      if (!password) { input.focus(); return; }
      if (busy) return;
      busy = true;
      unlock.disabled = true;
      input.disabled = true;
      error.hidden = true;
      try {
        var link = await api('/shared-links/login?key=' + encodeURIComponent(key), {
          method: 'POST',
          skipAuth: true,
          json: { key: key, password: password }
        });
        state.sharePassword = password;
        openShareLink(link);
      } catch (err) {
        busy = false;
        unlock.disabled = false;
        input.disabled = false;
        // "shared link not found" means the key itself is gone, not the password.
        if (err && err.status === 401 && /not found/i.test(err.message || '')) {
          renderShareError(err.message);
          return;
        }
        error.textContent = err && err.status === 401
          ? 'Incorrect password. Try again.'
          : (err && err.message) || 'Could not unlock this link.';
        error.hidden = false;
        input.select();
      }
    }

    input.focus();
  }

  function renderShareError(message) {
    var app = $('#app');
    app.className = 'share-page';
    app.replaceChildren();
    var box = el('div', 'share-locked');
    var mark = el('div', 'brand-mark');
    mark.appendChild(icon('photos'));
    box.appendChild(mark);
    box.appendChild(el('h1', '', 'Link unavailable'));
    box.appendChild(el('p', '', message));
    app.appendChild(box);
  }

  function renderShareContent(link, assets) {
    var app = $('#app');
    app.replaceChildren();
    state.feed = assets.slice();
    state.feedMode = 'share';

    var head = el('header', 'share-head');
    var brand = el('div', 'share-brand');
    var mark = el('span', 'brand-mark');
    mark.appendChild(icon('photos'));
    brand.appendChild(mark);
    brand.appendChild(el('span', '', 'Stainich'));
    head.appendChild(brand);
    head.appendChild(el('span', 'share-tag', link.type === 'ALBUM' ? 'Shared album' : 'Shared photos'));
    if (assets.length && link.allowDownload !== false) head.appendChild(selectToggleButton());
    app.appendChild(head);

    var titleWrap = el('div', 'share-title-wrap');
    var title = (link.album && link.album.albumName) || link.description || 'Shared photos';
    titleWrap.appendChild(el('h1', 'share-title', title));
    titleWrap.appendChild(el('p', 'share-sub', assets.length + ' item' + (assets.length === 1 ? '' : 's') + ' · Shared via Stainich'));
    var blurb = (link.album && link.album.description) || link.description || '';
    if (blurb && blurb !== title) titleWrap.appendChild(el('p', 'share-note', blurb));
    app.appendChild(titleWrap);
    document.title = title + ' · Stainich';

    var body = el('div', 'share-body');
    if (!assets.length) {
      var empty = el('div', 'empty');
      empty.appendChild(icon('image'));
      empty.appendChild(el('h3', '', 'Nothing shared yet'));
      empty.appendChild(el('p', '', 'The owner has not added photos to this link.'));
      body.appendChild(empty);
    } else {
      var feed = el('div', 'feed');
      appendAssetGroups(feed, assets);
      body.appendChild(feed);
    }
    app.appendChild(body);

    var foot = el('footer', 'share-foot');
    foot.appendChild(document.createTextNode('Shared with '));
    foot.appendChild(el('strong', '', 'Stainich'));
    app.appendChild(foot);
  }

  /* ---------------- auth screens ---------------- */

  function authArt() {
    var art = el('aside', 'auth-art');
    var brand = el('div', 'auth-brand');
    var mark = el('span', 'brand-mark');
    mark.appendChild(icon('photos'));
    brand.appendChild(mark);
    brand.appendChild(el('span', 'auth-brand-name', 'Stainich'));
    art.appendChild(brand);

    var copy = el('div', 'auth-copy');
    var h = el('h2', '');
    h.appendChild(document.createTextNode('Your photos, '));
    h.appendChild(el('em', '', 'home again.'));
    copy.appendChild(h);
    copy.appendChild(el('p', '', 'A tiny self-hosted library that keeps originals on your NAS, streams video without the hairpin, and renders instant ThumbHash previews.'));
    var features = el('div', 'auth-features');
    [
      ['photos', 'Timeline, albums, people and places'],
      ['video', 'Videos stream directly from the WebDAV host'],
      ['shield', 'Private by default — no cloud, no analytics']
    ].forEach(function (row) {
      var feature = el('div', 'auth-feature');
      feature.appendChild(icon(row[0]));
      feature.appendChild(el('span', '', row[1]));
      features.appendChild(feature);
    });
    copy.appendChild(features);
    art.appendChild(copy);
    art.appendChild(el('div', ''));
    return art;
  }

  function authField(labelText, type, name, autocomplete, placeholder) {
    var field = el('div', 'field');
    var label = el('label', '', labelText);
    label.htmlFor = 'auth-' + name;
    var input = el('input', 'input');
    input.type = type;
    input.id = 'auth-' + name;
    input.name = name;
    input.autocomplete = autocomplete || 'off';
    input.required = true;
    if (placeholder) input.placeholder = placeholder;
    field.appendChild(label);
    field.appendChild(input);
    return { field: field, input: input };
  }

  /* ---------------- passkeys (WebAuthn) ---------------- */

  // A passkey ceremony hands binary members to the browser and back, so these two
  // helpers are the whole of the base64url <-> ArrayBuffer conversion the API and
  // navigator.credentials need.
  function pkBytesFrom(value) {
    var b64 = String(value === undefined || value === null ? '' : value).replace(/-/g, '+').replace(/_/g, '/');
    while (b64.length % 4) b64 += '=';
    var binary = atob(b64);
    var bytes = new Uint8Array(binary.length);
    for (var i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
    return bytes;
  }

  function pkB64From(buffer) {
    var bytes = new Uint8Array(buffer || new ArrayBuffer(0));
    var binary = '';
    for (var i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i]);
    return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }

  function passkeysSupported() {
    return !!(window.PublicKeyCredential && navigator.credentials);
  }

  function credentialDescriptors(entries) {
    return (entries || []).map(function (entry) {
      var descriptor = { type: 'public-key', id: pkBytesFrom(entry.id) };
      if (entry.transports && entry.transports.length) descriptor.transports = entry.transports;
      return descriptor;
    });
  }

  // passkeySignIn is the whole discoverable-credential login: ask for a challenge,
  // let the browser pick a passkey, post the signed assertion. No account name is
  // needed, so the button works for a device holding a synced passkey.
  async function passkeySignIn() {
    if (!passkeysSupported()) throw new Error('This browser does not support passkeys.');
    var options = await api('/passkeys/authentication/start', { method: 'POST', skipAuth: true, json: {} });
    var publicKey = {
      challenge: pkBytesFrom(options.challenge),
      rpId: options.rpId,
      timeout: options.timeout || 120000,
      userVerification: options.userVerification || 'preferred'
    };
    var allowCredentials = credentialDescriptors(options.allowCredentials);
    if (allowCredentials.length) publicKey.allowCredentials = allowCredentials;

    var credential;
    try {
      credential = await navigator.credentials.get({ publicKey: publicKey });
    } catch (err) {
      throw new Error(err && err.name === 'NotAllowedError'
        ? 'No passkey was used. Try again or sign in with your password.'
        : 'This browser could not use a passkey.');
    }
    var res = await api('/passkeys/authentication/finish', {
      method: 'POST',
      skipAuth: true,
      json: {
        id: credential.id,
        rawId: pkB64From(credential.rawId),
        type: credential.type,
        response: {
          clientDataJSON: pkB64From(credential.response.clientDataJSON),
          authenticatorData: pkB64From(credential.response.authenticatorData),
          signature: pkB64From(credential.response.signature),
          userHandle: credential.response.userHandle ? pkB64From(credential.response.userHandle) : ''
        }
      }
    });
    await completeAuth(res);
  }

  // passkeyRegister runs the create() ceremony for the signed-in user.
  async function passkeyRegister(name) {
    if (!passkeysSupported()) throw new Error('This browser does not support passkeys.');
    var options = await api('/passkeys/registration/start', { method: 'POST', json: {} });
    var publicKey = {
      challenge: pkBytesFrom(options.challenge),
      rp: { id: options.rp.id, name: options.rp.name },
      user: {
        id: pkBytesFrom(options.user.id),
        name: options.user.name,
        displayName: options.user.displayName
      },
      pubKeyCredParams: options.pubKeyCredParams,
      authenticatorSelection: options.authenticatorSelection,
      attestation: options.attestation || 'none',
      timeout: options.timeout || 120000
    };
    var excludeCredentials = credentialDescriptors(options.excludeCredentials);
    if (excludeCredentials.length) publicKey.excludeCredentials = excludeCredentials;

    var credential;
    try {
      credential = await navigator.credentials.create({ publicKey: publicKey });
    } catch (err) {
      if (err && err.name === 'InvalidStateError') throw new Error('This device already has a passkey for your account.');
      if (err && err.name === 'NotAllowedError') throw new Error('The passkey was not created.');
      throw new Error('The passkey could not be created.');
    }
    var transports = [];
    if (credential.response.getTransports) {
      try { transports = credential.response.getTransports() || []; } catch (e) { transports = []; }
    }
    return api('/passkeys/registration/finish', {
      method: 'POST',
      json: {
        name: name,
        id: credential.id,
        rawId: pkB64From(credential.rawId),
        type: credential.type,
        response: {
          clientDataJSON: pkB64From(credential.response.clientDataJSON),
          attestationObject: pkB64From(credential.response.attestationObject),
          transports: transports
        }
      }
    });
  }

  // openPasskeysModal is the account panel: list, add, rename and remove the
  // signed-in user's passkeys. It is reachable from the sidebar for every account,
  // not only admins, because a passkey belongs to the person who registered it.
  function openPasskeysModal() {
    var m = openModal('Passkeys');
    m.body.appendChild(el('p', 'panel-note',
      'A passkey signs you in with this device instead of a password. It is bound to the address this server is served on.'));

    var list = el('div', 'passkey-list');
    m.body.appendChild(list);

    var addBtn = actionButton('Add a passkey', 'key', async function () {
      if (!passkeysSupported()) { toast('This browser does not support passkeys', 'error'); return; }
      addBtn.disabled = true;
      try {
        var name = await promptDialog('Name this passkey', 'Name', defaultPasskeyName(), 'Add');
        if (!name) return;
        await passkeyRegister(name);
        toast('Passkey added', 'success');
        await refresh();
      } catch (err) {
        toast(err.message || 'The passkey could not be added', 'error');
      } finally {
        addBtn.disabled = false;
      }
    }, 'primary');
    m.body.appendChild(addBtn);
    m.foot.appendChild(actionButton('Done', null, m.close, 'ghost'));

    function defaultPasskeyName() {
      var ua = navigator.userAgent || '';
      if (/iPhone|iPad|iOS/.test(ua)) return 'This iPhone';
      if (/Android/.test(ua)) return 'This phone';
      if (/Macintosh/.test(ua)) return 'This Mac';
      if (/Windows/.test(ua)) return 'This PC';
      return 'This device';
    }

    async function refresh() {
      list.replaceChildren();
      var keys;
      try {
        keys = await api('/passkeys');
      } catch (err) {
        list.appendChild(el('p', 'panel-note', err.message || 'Could not read your passkeys.'));
        return;
      }
      if (!keys || !keys.length) {
        list.appendChild(el('p', 'panel-note', 'No passkeys yet. Add one from a device you sign in with.'));
        return;
      }
      keys.forEach(function (key) {
        var row = el('div', 'key-row');
        var meta = el('div', 'key-name');
        meta.appendChild(el('strong', '', key.name || 'Passkey'));
        meta.appendChild(el('span', '', 'Added ' + formatDateTime(key.createdAt)));
        row.appendChild(meta);

        var rename = actionButton('Rename', null, async function () {
          var name = await promptDialog('Rename passkey', 'Name', key.name || '', 'Save');
          if (!name) return;
          try {
            await api('/passkeys/' + encodeURIComponent(key.id), { method: 'PATCH', json: { name: name } });
            toast('Passkey renamed', 'success');
            await refresh();
          } catch (err) {
            toast(err.message || 'Could not rename the passkey', 'error');
          }
        }, 'ghost btn-sm');
        row.appendChild(rename);

        var remove = iconButton('trash', 'Remove this passkey', async function () {
          var ok = await confirmDialog('Remove passkey?',
            'Remove “' + (key.name || 'this passkey') + '”? You can register this device again later.', 'Remove', true);
          if (!ok) return;
          try {
            await api('/passkeys/' + encodeURIComponent(key.id), { method: 'DELETE' });
            toast('Passkey removed', 'success');
            await refresh();
          } catch (err) {
            toast(err.message || 'Could not remove the passkey', 'error');
          }
        });
        row.appendChild(remove);
        list.appendChild(row);
      });
    }

    refresh();
  }

  function renderAuth(mode, message) {
    cleanupView();
    closeLightbox();
    state.activeModal = null;
    var modalRoot = $('#modal-root');
    if (modalRoot) modalRoot.replaceChildren();
    document.body.classList.remove('modal-open');
    state.shellBuilt = false;
    document.body.classList.remove('ready');
    var app = $('#app');
    app.className = 'auth';
    app.replaceChildren();
    app.appendChild(authArt());

    var main = el('main', 'auth-main');
    var card = el('div', 'auth-card');

    var mobileBrand = el('div', 'auth-mobile-brand');
    var mark = el('span', 'brand-mark');
    mark.appendChild(icon('photos'));
    mobileBrand.appendChild(mark);
    mobileBrand.appendChild(el('span', 'auth-brand-name', 'Stainich'));
    card.appendChild(mobileBrand);

    var setup = mode === 'setup';
    card.appendChild(el('div', 'auth-eyebrow', setup ? 'First run' : 'Welcome back'));
    card.appendChild(el('h1', 'auth-title', setup ? 'Set up your library' : 'Sign in to Stainich'));
    card.appendChild(el('p', 'auth-sub', setup ? 'Create the first administrator account for this server.' : 'Your photos are waiting.'));

    var error = el('div', 'error-text');
    if (message) { error.textContent = message; error.classList.add('show'); }
    card.appendChild(error);

    var form = el('form', '');
    form.noValidate = true;
    var nameField = setup ? authField('Name', 'text', 'name', 'name', 'Frankie') : null;
    var emailField = authField('Email', 'email', 'email', 'email', 'you@example.com');
    var passwordField = authField('Password', 'password', setup ? 'new-password' : 'current-password', setup ? 'At least 8 characters' : '');
    var confirmField = setup ? authField('Confirm password', 'password', 'confirm', 'new-password', '') : null;

    if (nameField) form.appendChild(nameField.field);
    form.appendChild(emailField.field);
    form.appendChild(passwordField.field);
    if (confirmField) form.appendChild(confirmField.field);

    var submit = el('button', 'btn btn-primary');
    submit.type = 'submit';
    submit.appendChild(el('span', 'btn-label', setup ? 'Create library' : 'Sign in'));
    form.appendChild(submit);
    card.appendChild(form);

    // Only offer a passkey where the browser can actually run the ceremony, and
    // never during setup: there is no account to hold one yet.
    if (!setup && passkeysSupported()) {
      var passkeyBtn = el('button', 'btn btn-ghost');
      passkeyBtn.type = 'button';
      passkeyBtn.appendChild(icon('key'));
      passkeyBtn.appendChild(el('span', 'btn-label', 'Sign in with a passkey'));
      passkeyBtn.addEventListener('click', async function () {
        error.classList.remove('show');
        passkeyBtn.disabled = true;
        try {
          await passkeySignIn();
        } catch (err) {
          showError(err.message || 'Sign in with a passkey failed.');
        } finally {
          passkeyBtn.disabled = false;
        }
      });
      card.appendChild(passkeyBtn);
    }

    // Single sign-on, when this deployment has a provider. The button is added
    // only after the server says it has one, so a server without OAuth shows no
    // sign-in option it cannot honour.
    if (!setup) loadOAuthButton(card, error);

    card.appendChild(el('p', 'auth-hint', setup
      ? 'The same account works in the official Immich v3.4.2 mobile app.'
      : 'Sessions are kept with a cookie and a Bearer token on this device.'));

    var switchText = el('p', 'auth-switch', setup ? 'Already set up?' : 'Starting fresh?');
    var switchBtn = el('button', '', setup ? 'Sign in instead' : 'Create the first admin');
    switchBtn.type = 'button';
    switchBtn.addEventListener('click', function () {
      if (setup) renderLogin();
      else renderSetup();
    });
    switchText.appendChild(switchBtn);
    card.appendChild(switchText);

    main.appendChild(card);
    app.appendChild(main);

    form.addEventListener('submit', async function (e) {
      e.preventDefault();
      error.classList.remove('show');
      var email = emailField.input.value.trim();
      var password = passwordField.input.value;
      if (!email || !password) { showError('Enter your email and password.'); return; }
      if (setup) {
        if (!nameField.input.value.trim()) { showError('Enter your name.'); return; }
        if (password.length < 8) { showError('Use at least 8 characters for the password.'); return; }
        if (password !== confirmField.input.value) { showError('The passwords do not match.'); return; }
      }
      setBusy(true);
      try {
        var res;
        if (setup) {
          res = await api('/auth/admin-sign-up', { method: 'POST', skipAuth: true, json: { email: email, password: password, name: nameField.input.value.trim() } });
          if (!(res && (res.accessToken || res.access_token))) {
            res = await api('/auth/login', { method: 'POST', skipAuth: true, json: { email: email, password: password } });
          }
        } else {
          res = await api('/auth/login', { method: 'POST', skipAuth: true, json: { email: email, password: password } });
        }
        await completeAuth(res);
      } catch (err) {
        showError(err.message || 'Sign in failed.');
        setBusy(false);
      }
    });

    function showError(msg) {
      error.textContent = msg;
      error.classList.add('show');
    }
    function setBusy(busy) {
      submit.disabled = busy;
      submit.replaceChildren();
      if (busy) submit.appendChild(el('span', 'spinner'));
      submit.appendChild(el('span', 'btn-label', busy ? (setup ? 'Creating…' : 'Signing in…') : (setup ? 'Create library' : 'Sign in')));
    }

    setTimeout(function () {
      if (setup) nameField.input.focus();
      else emailField.input.focus();
    }, 60);
  }

  function renderLogin(message) {
    renderAuth('login', message || '');
  }

  function renderSetup(message) {
    renderAuth('setup', message || '');
  }

  // oauthButtonText comes from /server/config, which init() already fetched;
  // empty means no provider is configured.
  var oauthButtonText = '';

  async function loadOAuthButton(card, error) {
    var features = null;
    try { features = await api('/server/features', { skipAuth: true }); } catch (e) { return; }
    if (!features || features.oauth !== true) return;
    var btn = el('button', 'btn btn-ghost');
    btn.type = 'button';
    btn.appendChild(icon('key'));
    btn.appendChild(el('span', 'btn-label', oauthButtonText || 'Login with OAuth'));
    btn.addEventListener('click', async function () {
      error.classList.remove('show');
      btn.disabled = true;
      try {
        var res = await api('/oauth/authorize', {
          method: 'POST',
          skipAuth: true,
          json: { redirectUri: location.origin + '/login' }
        });
        if (!res || !res.url) throw new Error('The server did not return a sign-in URL.');
        location.assign(res.url);
      } catch (err) {
        error.textContent = err.message || 'Could not start the single sign-on.';
        error.classList.add('show');
        btn.disabled = false;
      }
    });
    card.appendChild(btn);
  }

  // oauthCallbackParams reports the provider's redirect back to the login page,
  // which arrives as ?code=...&state=...; the path without the query is where the
  // browser is left afterwards.
  function oauthCallbackParams() {
    var path = location.pathname;
    if (path !== '/login' && path !== '/') return null;
    var params = new URLSearchParams(location.search);
    if (!params.get('code') || !params.get('state')) return null;
    return { url: location.href, path: path };
  }

  async function completeAuth(res) {
    var token = res && (res.accessToken || res.access_token || (res.authentication && res.authentication.accessToken));
    if (!token) throw new Error('The server did not return an access token.');
    saveSession(token);
    var loginUser = normalizeUser(res);
    var rawAdmin = res && (res.isAdmin !== undefined ? res.isAdmin : (res.user && res.user.isAdmin));
    var user = loginUser;
    try {
      var me = await api('/users/me');
      var fresh = normalizeUser(me);
      if (fresh && fresh.id) {
        if (!fresh.isAdmin && rawAdmin === true) fresh.isAdmin = true;
        user = fresh;
      }
    } catch (e) { /* the login payload is enough */ }
    if (!user || !user.id) throw new Error('Could not load your account.');
    rememberAdmin(!!user.isAdmin);
    state.user = user;
    if (location.pathname === '/login') history.replaceState({}, '', '/');
    renderShell();
    route();
    toast('Signed in', 'success');
  }

  /* ---------------- shell + routing ---------------- */

  var NAV = [
    { id: 'photos', label: 'Photos', icon: 'photos', path: '/' },
    { id: 'favorites', label: 'Favorites', icon: 'heart', path: '/favorites' },
    { id: 'memories', label: 'Memories', icon: 'memories', path: '/memories' },
    { id: 'archive', label: 'Archive', icon: 'archive', path: '/archive' },
    { id: 'albums', label: 'Albums', icon: 'albums', path: '/albums' },
    { id: 'people', label: 'People', icon: 'people', path: '/people' },
    { id: 'search', label: 'Places', icon: 'search', path: '/search' },
    { id: 'upload', label: 'Upload', icon: 'upload', path: '/upload' },
    { id: 'trash', label: 'Trash', icon: 'trash', path: '/trash' },
    { id: 'admin', label: 'Admin', icon: 'admin', path: '/admin', admin: true }
  ];

  function navLink(item, mobile) {
    var a = el('a', mobile ? 'tab-item' : 'nav-item');
    a.href = item.path;
    a.dataset.nav = item.id;
    a.appendChild(icon(item.icon));
    a.appendChild(el('span', '', item.label));
    a.addEventListener('click', function (e) {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      navigate(item.path);
    });
    return a;
  }

  function avatarLetter(user) {
    var name = (user && (user.name || user.email)) || '?';
    return name.trim().charAt(0).toUpperCase() || '?';
  }

  function renderShell() {
    state.shellBuilt = true;
    state.sharedKey = '';
    state.sharedLink = null;
    state.sharePassword = '';
    document.body.classList.add('ready');
    var app = $('#app');
    app.className = 'shell';
    app.replaceChildren();

    var sidebar = el('aside', 'sidebar');
    var head = el('div', 'side-head');
    var mark = el('span', 'brand-mark');
    mark.appendChild(icon('photos'));
    head.appendChild(mark);
    var brandText = el('div', '');
    brandText.appendChild(el('div', 'side-brand', 'Stainich'));
    brandText.appendChild(el('div', 'side-tag', 'Photo library'));
    head.appendChild(brandText);
    sidebar.appendChild(head);

    var nav = el('nav', 'nav');
    NAV.filter(function (item) { return !item.admin || (state.user && state.user.isAdmin); }).forEach(function (item) {
      nav.appendChild(navLink(item, false));
    });
    sidebar.appendChild(nav);

    var foot = el('div', 'side-foot');
    var themeBtn = el('button', 'theme-btn');
    themeBtn.type = 'button';
    themeBtn.id = 'theme-toggle';
    themeBtn.appendChild(icon('theme-system'));
    themeBtn.appendChild(el('span', 'theme-btn-label', 'System'));
    themeBtn.addEventListener('click', cycleTheme);
    foot.appendChild(themeBtn);
    var userChip = el('div', 'user-chip');
    userChip.appendChild(el('span', 'avatar', avatarLetter(state.user)));
    var meta = el('div', 'user-meta');
    meta.appendChild(el('div', 'user-name', (state.user && state.user.name) || 'User'));
    meta.appendChild(el('div', 'user-mail', (state.user && state.user.email) || ''));
    userChip.appendChild(meta);
    var passkeyBtn = iconButton('key', 'Passkeys', openPasskeysModal);
    userChip.appendChild(passkeyBtn);
    var logout = iconButton('logout', 'Sign out', signOut, 'logout-btn');
    userChip.appendChild(logout);
    foot.appendChild(userChip);
    sidebar.appendChild(foot);

    var main = el('main', 'main');
    var topbar = el('header', 'topbar');
    var pageHead = el('div', 'page-head');
    var title = el('h1', 'page-title', 'Photos');
    title.id = 'page-title';
    var subtitle = el('p', 'page-subtitle', '');
    subtitle.id = 'page-subtitle';
    pageHead.appendChild(title);
    pageHead.appendChild(subtitle);
    var actions = el('div', 'page-actions');
    actions.id = 'page-actions';
    topbar.appendChild(pageHead);
    topbar.appendChild(actions);
    var view = el('section', 'view');
    view.id = 'view';
    main.appendChild(topbar);
    main.appendChild(view);

    var tabbar = el('nav', 'tabbar');
    NAV.filter(function (item) { return !item.admin || (state.user && state.user.isAdmin); }).forEach(function (item) {
      tabbar.appendChild(navLink(item, true));
    });

    app.appendChild(sidebar);
    app.appendChild(main);
    app.appendChild(tabbar);

    state.activeNav = null;
    updateThemeButton();
  }

  async function signOut() {
    try { await api('/auth/logout', { method: 'POST' }); } catch (e) { /* best effort */ }
    clearSession();
    renderLogin();
    toast('Signed out', 'info');
  }

  function setActiveNav(id) {
    state.activeNav = id;
    $$('.nav-item, .tab-item').forEach(function (a) {
      a.classList.toggle('active', a.dataset.nav === id);
    });
  }

  function setHeader(title, subtitle, actions) {
    var titleEl = $('#page-title');
    if (!titleEl) return;
    titleEl.textContent = title || 'Stainich';
    var subEl = $('#page-subtitle');
    if (subEl) subEl.textContent = subtitle || '';
    var box = $('#page-actions');
    if (box) {
      box.replaceChildren();
      (actions || []).forEach(function (item) { if (item) box.appendChild(item); });
    }
    document.title = title ? title + ' · Stainich' : 'Stainich';
  }

  function renderErrorState(view, message, title) {
    view.replaceChildren();
    var empty = el('div', 'empty');
    empty.appendChild(icon('info'));
    empty.appendChild(el('h3', '', title || 'Something went wrong'));
    empty.appendChild(el('p', '', message || 'Please try again.'));
    view.appendChild(empty);
  }

  function cleanupView() {
    if (state.adminTimer) { clearInterval(state.adminTimer); state.adminTimer = null; }
    if (state.searchTimer) { clearTimeout(state.searchTimer); state.searchTimer = null; }
    if (state.feedObserver) { state.feedObserver.disconnect(); state.feedObserver = null; }
    clearSelectMode();
    state.feedEl = null;
    state.feedSentinel = null;
    state.emptyEl = null;
    state.albumContext = null;
    state.sharedKey = '';
    state.sharePassword = '';
    state.feedSeq++;
  }

  function navigate(path) {
    if (path === location.pathname) { route(); return; }
    history.pushState({}, '', path);
    route();
  }

  function route() {
    if (!state.shellBuilt) return;
    cleanupView();
    closeLightbox();
    var path = location.pathname.replace(/\/+$/, '') || '/';
    var m;
    if (path === '/') return viewPhotos();
    if (path === '/favorites') return viewFavorites();
    if (path === '/memories') return viewMemories();
    if (path === '/archive') return viewArchive();
    if (path === '/albums') return viewAlbums();
    if ((m = path.match(/^\/albums\/([^/]+)$/))) return viewAlbum(decodeURIComponent(m[1]));
    if (path === '/people') return viewPeople();
    if ((m = path.match(/^\/people\/([^/]+)$/))) return viewPerson(decodeURIComponent(m[1]));
    if (path === '/search') return viewSearch();
    if (path === '/trash') return viewTrash();
    if (path === '/upload') return viewUpload();
    if (path === '/admin') return viewAdmin();
    if (path === '/login') { renderLogin(); return; }
    viewPhotos();
  }

  /* ---------------- global events ---------------- */

  function bindGlobalKeys() {
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') {
        if (state.activeModal) { state.activeModal(); e.preventDefault(); return; }
        if (state.lightbox.open) { closeLightbox(); e.preventDefault(); return; }
        if (state.selectMode && state.selected.size) { clearSelection(); e.preventDefault(); return; }
      }
      // "/" jumps to the search field from anywhere, unless the keystroke
      // belongs to a text field or an overlay is open. preventDefault keeps
      // the slash itself out of the input.
      if (e.key === '/' && !e.metaKey && !e.ctrlKey && !e.altKey && !state.lightbox.open && !state.activeModal) {
        var slashTarget = e.target;
        var slashTag = (slashTarget && slashTarget.tagName || '').toLowerCase();
        if (slashTag === 'input' || slashTag === 'textarea' || slashTag === 'select' || (slashTarget && slashTarget.isContentEditable)) return;
        var searchInput = document.getElementById('search-input');
        if (!searchInput) {
          if (!state.shellBuilt || !state.user) return;
          e.preventDefault();
          navigate('/search');
          searchInput = document.getElementById('search-input');
        }
        if (searchInput) {
          e.preventDefault();
          searchInput.focus();
        }
        return;
      }
      if (!state.lightbox.open || state.activeModal) return;
      var tag = (e.target && e.target.tagName || '').toLowerCase();
      if (tag === 'input' || tag === 'textarea' || tag === 'select' || tag === 'video' || (e.target && e.target.isContentEditable)) return;
      if (e.key === 'ArrowLeft') { lightboxStep(-1); e.preventDefault(); }
      else if (e.key === 'ArrowRight') { lightboxStep(1); e.preventDefault(); }
      else if (e.key === 'f' || e.key === 'F') { if (!state.sharedKey) toggleFavorite(); }
      else if (e.key === 'i' || e.key === 'I') toggleInfo();
      else if (e.key === 'z' || e.key === 'Z') { if (!state.lb.zoom.hidden) { e.preventDefault(); toggleZoom(); } }
      else if (e.key === 'p' || e.key === 'P') { e.preventDefault(); toggleSlideshow(); }
      else if (e.key === '+' || e.key === '=') { e.preventDefault(); zoomCentered(state.zoom.scale * 1.25, true); }
      else if (e.key === '-' || e.key === '_') { e.preventDefault(); zoomCentered(state.zoom.scale / 1.25, true); }
      else if (e.key === '0') { e.preventDefault(); resetZoom(true); }
    });
    window.addEventListener('popstate', route);
  }

  async function init() {
    setupLazyLoader();
    bindGlobalKeys();
    state.token = '';
    try { state.token = localStorage.getItem(TOKEN_KEY) || ''; } catch (e) { state.token = ''; }

    if (isSharePath()) {
      renderSharePage();
      return;
    }

    var config = null;
    try { config = await api('/server/config', { skipAuth: true }); } catch (e) { /* older server */ }
    if (config && config.isInitialized === false) {
      renderSetup();
      return;
    }
    oauthButtonText = (config && config.oauthButtonText) || '';

    // The provider redirects back here with the code and state. Exchange them
    // for a session, then leave the address bar on the plain login path so a
    // reload cannot replay a code that was already spent.
    var oauth = oauthCallbackParams();
    if (oauth) {
      try {
        var oauthRes = await api('/oauth/callback', { method: 'POST', skipAuth: true, json: { url: oauth.url } });
        history.replaceState({}, '', oauth.path);
        await completeAuth(oauthRes);
      } catch (err) {
        history.replaceState({}, '', oauth.path);
        renderLogin((err && err.message) || 'Single sign-on failed.');
      }
      return;
    }

    if (!state.token) {
      renderLogin();
      return;
    }
    try {
      var me = await api('/users/me');
      state.user = normalizeUser(me);
      if (!state.user || !state.user.id) throw new Error('Could not load your account.');
      if (!state.user.isAdmin && adminHint()) state.user.isAdmin = true;
      renderShell();
      route();
    } catch (err) {
      clearSession();
      renderLogin(err && err.status === 401 ? '' : 'Could not reach Stainich: ' + (err.message || 'unknown error'));
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
