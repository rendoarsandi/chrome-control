package dom

// queryShadowSelectorJS defines a helper that queries document and open shadow roots in breadth-first order.
const queryShadowSelectorJS = `  const queryShadowSelector = (sel, shouldSearchShadow) => {
    let match = document.querySelector(sel);
    if (!match && (!shouldSearchShadow || shouldSearchShadow())) {
      const roots = [document];
      for (let i = 0; i < roots.length && !match; i++) {
        for (const el of roots[i].querySelectorAll('*')) {
          if (el.shadowRoot) {
            match = el.shadowRoot.querySelector(sel);
            if (match) break;
            roots.push(el.shadowRoot);
          }
        }
      }
    }
    return match || null;
  };`

// collectShadowRootsJS defines a helper that collects root and all nested open shadow roots in breadth-first order.
const collectShadowRootsJS = `  const collectShadowRoots = (root) => {
    const roots = root ? [root] : [];
    for (let i = 0; i < roots.length; i++) {
      for (const el of roots[i].querySelectorAll('*')) {
        if (el.shadowRoot) roots.push(el.shadowRoot);
      }
    }
    return roots;
  };`

// shadowRootTextJS defines a helper that extracts child innerText lines from an open shadow root.
const shadowRootTextJS = `  const shadowRootText = (root) => Array.from(root.children).map(child => child.innerText || '').join('\n');`

// CollectDOMJS is executed in each frame via Runtime.evaluate with returnByValue: true.
// It retains actual DOM nodes on the isolated-world observation tracker and returns structured metadata directly.
const CollectDOMJS = `function(opts) {
` + queryShadowSelectorJS + `
` + collectShadowRootsJS + `
` + shadowRootTextJS + `
  const {
    maxElements = 160,
    maxText = 12000,
    viewportOnly = false,
    scope = null,
    filter = null,
    roles = null,
    includeBbox = false,
    snapshotId = '',
  } = opts || {};
  const effectiveMaxElements = maxElements > 0 ? maxElements : 0;
  const effectiveMaxText = maxText > 0 ? maxText : 0;
  const nodes = [];
  const interactive = [
    'a',
    'button',
    'input:not([type="hidden"])',
    'textarea',
    'select',
    'summary',
    '[onclick]',
    '[aria-haspopup]',
    '[role="button"]',
    '[role="link"]',
    '[role="checkbox"]',
    '[role="radio"]',
    '[role="tab"]',
    '[role="textbox"]',
    '[role="combobox"]',
    '[role="listbox"]',
    '[role="option"]',
    '[role="menuitem"]',
    '[role="menuitemcheckbox"]',
    '[role="menuitemradio"]',
    '[role="switch"]',
    '[role="searchbox"]',
    '[role="slider"]',
    '[role="spinbutton"]',
    '[role="treeitem"]',
    '[contenteditable]:not([contenteditable="false"])',
    '[tabindex]:not([tabindex="-1"])',
    'video',
    'audio',
  ].join(',');

  const skipScrollTags = new Set([
    'SCRIPT', 'STYLE', 'META', 'LINK', 'HEAD', 'TITLE', 'NOSCRIPT', 'TEMPLATE',
    'BR', 'HR', 'IMG', 'INPUT', 'OPTION', 'OPTGROUP', 'SOURCE', 'TRACK', 'WBR',
  ]);

  const nonEmptyInnerText = el => (el.textContent && el.textContent.trim() ? el.innerText : '');

  const visible = (element, box = element.getBoundingClientRect()) => {
    if (!box.width || !box.height) return false;
    if (element.checkVisibility) return element.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true });
    const style = getComputedStyle(element);
    return style.visibility !== 'hidden' && style.display !== 'none' && style.opacity !== '0';
  };

  const scrollableCache = new Map();
  const scrollable = element => {
    if (scrollableCache.has(element)) return scrollableCache.get(element);
    const canScrollY = element.scrollHeight > element.clientHeight + 1;
    const canScrollX = element.scrollWidth > element.clientWidth + 1;
    let result = false;
    if (canScrollY || canScrollX) {
      const style = getComputedStyle(element);
      result = (canScrollY && /auto|scroll/.test(style.overflowY)) ||
        (canScrollX && /auto|scroll/.test(style.overflowX));
    }
    scrollableCache.set(element, result);
    return result;
  };

  const detectChallenge = () => {
    const href = location.href || '';
    const title = document.title || '';
    if (/recaptcha\/api2|google\.com\/recaptcha/i.test(href) || document.querySelector('iframe[src*="recaptcha"], .g-recaptcha, [data-sitekey][class*="recaptcha"]')) {
      return { kind: 'recaptcha', reason: 'Detected a reCAPTCHA verification widget.' };
    }
    if (/hcaptcha\.com/i.test(href) || document.querySelector('iframe[src*="hcaptcha.com"], .h-captcha')) {
      return { kind: 'hcaptcha', reason: 'Detected an hCaptcha verification widget.' };
    }
    if (
      /challenges\.cloudflare\.com/i.test(href) ||
      document.querySelector('iframe[src*="challenges.cloudflare.com"], .cf-turnstile, #turnstile-wrapper, #challenge-form') ||
      (/^(?:just a moment|attention required)/i.test(title.trim()) && document.querySelector('#cf-wrapper, #challenge-running, #challenge-stage, [id*="cf-chl"]'))
    ) {
      return { kind: 'turnstile', reason: 'Detected a Cloudflare verification challenge.' };
    }
    if (document.querySelector('iframe[src*="arkoselabs.com"], iframe[src*="funcaptcha.com"]')) {
      return { kind: 'arkose', reason: 'Detected an Arkose/FunCaptcha verification challenge.' };
    }
    if (document.querySelector('iframe[src*="captcha-delivery.com"], #px-captcha')) {
      return { kind: 'captcha', reason: 'Detected a bot verification challenge.' };
    }
    return null;
  };

  const key = Symbol.for('chrome-control.observation');
  const tracker = globalThis[key] ||= {
    revision: 0,
    shadowDirty: true,
    docShadowRoots: [],
    styleVersion: 0,
    sheetCache: new WeakMap(),
    observedRoots: new Set(),
  };
  if (tracker.shadowDirty === undefined) tracker.shadowDirty = true;
  if (!tracker.docShadowRoots) tracker.docShadowRoots = [];
  if (tracker.styleVersion === undefined) tracker.styleVersion = 0;
  if (!tracker.sheetCache) tracker.sheetCache = new WeakMap();
  if (!tracker.observedRoots) tracker.observedRoots = new Set();

  const isStyleMutation = rec => {
    const t = rec.target;
    if (t && (t.tagName === 'STYLE' || t.tagName === 'LINK')) return true;
    if (rec.type === 'characterData' && t?.parentNode?.tagName === 'STYLE') return true;
    if (rec.type === 'childList') {
      for (const list of [rec.addedNodes, rec.removedNodes]) {
        for (let j = 0; j < list.length; j++) {
          const n = list[j];
          if (n.nodeType === 1 && (n.tagName === 'STYLE' || n.tagName === 'LINK' || n.querySelector?.('style,link'))) {
            return true;
          }
        }
      }
    }
    return false;
  };

  tracker.applyMutations ||= records => {
    if (!records || !records.length) return;
    tracker.revision++;
    for (let i = 0; i < records.length; i++) {
      const rec = records[i];
      if (rec.type === 'childList') tracker.shadowDirty = true;
      if (isStyleMutation(rec)) tracker.styleVersion++;
    }
  };
  tracker.observer ||= new MutationObserver(tracker.applyMutations);
  const pendingMutations = tracker.observer.takeRecords();
  if (pendingMutations.length) tracker.applyMutations(pendingMutations);

  if (tracker.shadowDirty) {
    tracker.docShadowRoots = collectShadowRoots(document).slice(1);
    tracker.shadowDirty = false;
  }

  const desiredObserved = [document, ...tracker.docShadowRoots];
  let observerNeedsReset = desiredObserved.length !== tracker.observedRoots.size;
  if (!observerNeedsReset) {
    for (let i = 0; i < desiredObserved.length; i++) {
      if (!tracker.observedRoots.has(desiredObserved[i])) {
        observerNeedsReset = true;
        break;
      }
    }
  }
  if (observerNeedsReset) {
    tracker.observer.disconnect();
    tracker.observedRoots = new Set(desiredObserved);
    for (const root of desiredObserved) {
      tracker.observer.observe(root, { subtree: true, childList: true, attributes: true, characterData: true });
    }
  }

  let scopedRoot = document;
  let scopeMatched = true;
  if (scope) {
    try {
      scopedRoot = queryShadowSelector(scope, () => tracker.docShadowRoots.length > 0);
      if (!scopedRoot) scopeMatched = false;
    } catch {
      scopeMatched = false;
      scopedRoot = null;
    }
  }

  let roots;
  if (!scopedRoot) {
    roots = [];
  } else if (scopedRoot === document) {
    roots = [document, ...tracker.docShadowRoots];
  } else if (!tracker.docShadowRoots.length) {
    roots = [scopedRoot];
  } else {
    roots = [scopedRoot];
    for (const sr of tracker.docShadowRoots) {
      let host = sr.host;
      let hop = 0;
      let inside = false;
      while (host) {
        if ((hop > 0 && scopedRoot === host) || (scopedRoot !== host && scopedRoot.contains?.(host))) {
          inside = true;
          break;
        }
        const r = host.getRootNode();
        host = r instanceof ShadowRoot ? r.host : null;
        hop++;
      }
      if (inside) roots.push(sr);
    }
  }
  const shadowText = roots.slice(1).map(shadowRootText);

  const fnv1a = str => {
    let hash = 2166136261;
    for (let index = 0; index < str.length; index++) hash = Math.imul(hash ^ str.charCodeAt(index), 16777619);
    return String(hash >>> 0);
  };
  const hashTextDigest = (bodyVal, shadowList) => fnv1a(JSON.stringify([bodyVal, ...shadowList]));

  tracker.stamp = (retained, cached) => {
    const list = retained || tracker.nodes;
    if (!list) return null;
    const pending = tracker.observer.takeRecords();
    if (pending.length) tracker.applyMutations(pending);
    let textDigest;
    if (cached) {
      textDigest = 'textDigest' in cached
        ? cached.textDigest
        : hashTextDigest(document.body?.innerText, cached.shadowText ?? roots.slice(1).map(shadowRootText));
      tracker.textDigest = textDigest;
      tracker.textRevision = tracker.revision;
      tracker.fullDocument = Boolean(cached.fullDocument);
    } else {
      if (tracker.revision !== tracker.textRevision) return 'rev:' + tracker.revision;
      textDigest = tracker.fullDocument && tracker.textDigest !== undefined
        ? tracker.textDigest
        : hashTextDigest(document.body?.innerText, roots.slice(1).map(shadowRootText));
    }
    const boxes = cached?.boxes;
    const properties = list.map((node, index) => {
      const box = boxes?.[index] || node.getBoundingClientRect();
      return [node.isConnected, node.type === 'password' ? null : node.value,
        node.checked, node.disabled, node.scrollLeft, node.scrollTop, node.scrollHeight, node.scrollWidth,
        box.x, box.y, box.width, box.height, node.complete, node.naturalWidth,
        node.type === 'file' ? Array.from(node.files || []).map(file => [file.name, file.size]) : null];
    });
    return fnv1a(JSON.stringify([tracker.revision, location.href, document.title, innerWidth, innerHeight, scrollX, scrollY,
      textDigest, properties]));
  };

  const inferRole = element => {
    if (element.getAttribute('role')) return element.getAttribute('role');
    const tag = element.tagName.toLowerCase();
    if (tag === 'label' && element.control && ['checkbox', 'radio'].includes(element.control.type)) {
      return element.control.type;
    }
    if (tag === 'input') return ({ checkbox: 'checkbox', radio: 'radio', button: 'button', submit: 'button', range: 'slider', file: 'file_input', search: 'searchbox', number: 'spinbutton' })[element.type] || 'textbox';
    return ({ a: 'link', button: 'button', textarea: 'textbox', select: 'combobox', summary: 'button', img: 'img' })[tag] || (element.isContentEditable ? 'textbox' : tag);
  };

  const filterNeedle = typeof filter === 'string' && filter.trim() ? filter.trim().toLowerCase() : null;
  const roleSet = Array.isArray(roles) && roles.length ? new Set(roles.map(r => String(r).toLowerCase())) : null;
  const elements = [];
  const keptBoxes = [];
  const seen = new Set();
  let elementsTruncated = false;

  const consider = element => {
    if (seen.has(element)) return false;
    seen.add(element);

    const role = inferRole(element);
    if (roleSet && !roleSet.has(role.toLowerCase())) return false;

    const isMedia = element.tagName === 'VIDEO' || element.tagName === 'AUDIO';
    const mediaSrc = isMedia ? (element.currentSrc || element.getAttribute('src') || element.querySelector('source[src]')?.src || '') : '';
    const box = element.getBoundingClientRect();
    if (element.type !== 'file' && !(isMedia && (mediaSrc || element.controls)) && !visible(element, box)) return false;
    if (element.tagName === 'A' && !element.hasAttribute('href') && !element.hasAttribute('onclick') && getComputedStyle(element).cursor !== 'pointer') return false;

    const inViewport = box.bottom > 0 && box.right > 0 && box.top < innerHeight && box.left < innerWidth;
    if (viewportOnly && !inViewport && element.type !== 'file') return false;

    if (!filterNeedle && elements.length >= effectiveMaxElements) {
      elementsTruncated = true;
      return true;
    }

    const root = element.getRootNode();
    const labelledBy = (element.getAttribute('aria-labelledby') || '').split(/\s+/)
      .map(id => root.getElementById?.(id)?.textContent || '').join(' ').trim();
    const mediaLabel = isMedia
      ? ((mediaSrc && !mediaSrc.startsWith('data:') && !mediaSrc.startsWith('blob:') ? mediaSrc.split('/').pop()?.split('?')[0] : '') || element.tagName.toLowerCase())
      : '';
    const label = element.getAttribute('aria-label') || labelledBy ||
      Array.from(element.labels || []).map(item => nonEmptyInnerText(item)).join(' ') || nonEmptyInnerText(element) ||
      element.getAttribute('placeholder') || element.getAttribute('title') ||
      element.getAttribute('alt') || element.querySelector('img[alt]')?.getAttribute('alt') ||
      (['submit', 'button'].includes(element.type) ? element.value : '') ||
      (element.type === 'file' ? 'Choose file' : isMedia ? mediaLabel : scrollable(element) ? ('Scrollable ' + element.tagName.toLowerCase()) : '');
    const trimmedLabel = label.trim();
    const placeholder = element.getAttribute('placeholder') || '';
    const value = 'value' in element && !['password', 'file'].includes(element.type) ? String(element.value) : undefined;
    const href = element.tagName === 'A' && element.hasAttribute('href') ? element.href : undefined;

    if (filterNeedle) {
      const hay = [trimmedLabel, placeholder, value || '', href || '', role, element.tagName.toLowerCase()].join(' ').toLowerCase();
      if (!hay.includes(filterNeedle)) return false;
    }

    if (elements.length >= effectiveMaxElements) {
      elementsTruncated = true;
      return true;
    }

    const options = element.tagName === 'SELECT' ? Array.from(element.options) : undefined;
    const shownOptions = options?.filter((option, index) => index < 80 || option.selected);
    const isFocused = (root.activeElement || document.activeElement) === element;
    const ariaExpanded = element.getAttribute('aria-expanded');
    const ariaSelected = element.getAttribute('aria-selected');
    const ariaPressed = element.getAttribute('aria-pressed');
    const ariaInvalid = element.getAttribute('aria-invalid');
    const isRequired = Boolean(element.required || element.getAttribute('aria-required') === 'true');
    const isReadonly = Boolean(element.readOnly || element.getAttribute('aria-readonly') === 'true');
    const validationMessage = typeof element.validationMessage === 'string' && element.validationMessage ? element.validationMessage.slice(0, 300) : '';
    const labelControl = element.tagName === 'LABEL' && element.control && ['checkbox', 'radio'].includes(element.control.type) ? element.control : null;

    elements.push({
      index: nodes.length,
      tag: element.tagName.toLowerCase(),
      role,
      name: trimmedLabel.slice(0, 300),
      ...(trimmedLabel.length > 300 ? { name_truncated: true } : {}),
      disabled: element.matches(':disabled') || element.getAttribute('aria-disabled') === 'true' || Boolean(labelControl?.disabled),
      in_viewport: inViewport,
      ...(isFocused ? { focused: true } : {}),
      ...(element.type ? { type: element.type } : {}),
      ...(placeholder && placeholder !== trimmedLabel ? { placeholder: placeholder.slice(0, 200) } : {}),
      ...(isRequired ? { required: true } : {}),
      ...(isReadonly ? { readonly: true } : {}),
      ...(value !== undefined ? { value: value.slice(0, 2000), ...(value.length > 2000 ? { value_truncated: true, value_length: value.length } : {}) } : {}),
      ...(element.type === 'file' ? { accept: element.accept, multiple: element.multiple, files: Array.from(element.files || []).map(file => ({ name: file.name, size: file.size })) } : {}),
      ...('checked' in element ? { checked: element.checked } : labelControl ? { checked: labelControl.checked } : {}),
      ...(element.getAttribute('aria-checked') ? { aria_checked: element.getAttribute('aria-checked') } : {}),
      ...(ariaExpanded !== null ? { aria_expanded: ariaExpanded } : {}),
      ...(ariaSelected !== null ? { aria_selected: ariaSelected } : {}),
      ...(ariaPressed !== null ? { aria_pressed: ariaPressed } : {}),
      ...(ariaInvalid && ariaInvalid !== 'false' ? { aria_invalid: ariaInvalid } : {}),
      ...(validationMessage ? { validation_message: validationMessage } : {}),
      ...(options ? { options: shownOptions.map(option => ({ value: option.value, label: option.label, selected: option.selected })), ...(shownOptions.length < options.length ? { options_truncated: true } : {}) } : {}),
      ...(href ? { href } : {}),
      ...(element.tagName === 'IMG' ? { image: { loaded: element.complete && element.naturalWidth > 0, width: element.naturalWidth, height: element.naturalHeight } } : {}),
      ...(isMedia ? {
        media: {
          src: mediaSrc.slice(0, 2000),
          duration: Number.isFinite(element.duration) ? Math.round(element.duration * 100) / 100 : null,
          paused: Boolean(element.paused),
          muted: Boolean(element.muted),
          ended: Boolean(element.ended),
          ...(element.tagName === 'VIDEO' ? { width: element.videoWidth || 0, height: element.videoHeight || 0 } : {}),
        },
      } : {}),
      ...(scrollable(element) ? { scroll: { x: element.scrollLeft, y: element.scrollTop, max_x: element.scrollWidth - element.clientWidth, max_y: element.scrollHeight - element.clientHeight } } : {}),
      ...(includeBbox ? { bbox: { x: Math.round(box.x), y: Math.round(box.y), width: Math.round(box.width), height: Math.round(box.height) } } : {}),
    });
    nodes.push(element);
    keptBoxes.push(box);
    return false;
  };

  // Stage 1: interactive candidates.
  for (const root of roots) {
    if (elementsTruncated) break;
    if (root.matches?.(interactive) && consider(root)) break;
    for (const element of root.querySelectorAll(interactive)) {
      if (consider(element)) break;
    }
  }

  // Stage 2: hidden checkbox/radio labels.
  if (!elementsTruncated && (!roleSet || roleSet.has('checkbox') || roleSet.has('radio'))) {
    for (const root of roots) {
      if (elementsTruncated) break;
      for (const element of root.querySelectorAll('label')) {
        if (seen.has(element)) continue;
        if (element.control && ['checkbox', 'radio'].includes(element.control.type) && !visible(element.control)) {
          if (consider(element)) break;
        }
      }
    }
  }

  // Stage 3: scrollable containers.
  const stage3SkippedRoles = new Set([
    'button', 'link', 'checkbox', 'radio', 'tab', 'textbox', 'combobox', 'listbox',
    'option', 'menuitem', 'menuitemcheckbox', 'menuitemradio', 'switch', 'searchbox',
    'slider', 'spinbutton', 'treeitem', 'file_input', 'video', 'audio', 'img',
  ]);
  const stage3Roles = roleSet ? Array.from(roleSet).filter(r => !stage3SkippedRoles.has(r)) : null;

  if (!elementsTruncated && (!roleSet || stage3Roles.length > 0)) {
    const stage3MatchesFilter = (element, role) => {
      if (!filterNeedle) return true;
      const tag = element.tagName.toLowerCase();
      const parts = [
        tag,
        role,
        'scrollable ' + tag,
        element.getAttribute('aria-label') || '',
        element.getAttribute('placeholder') || '',
        element.getAttribute('title') || '',
        element.getAttribute('alt') || '',
      ];
      const labelledByAttr = element.getAttribute('aria-labelledby');
      if (labelledByAttr) {
        const r = element.getRootNode();
        for (const id of labelledByAttr.split(/\s+/)) {
          const ref = id && r.getElementById?.(id);
          if (ref?.textContent) parts.push(ref.textContent);
        }
      }
      if (element.labels?.length) {
        for (const item of element.labels) {
          if (item.textContent) parts.push(item.textContent);
        }
      }
      if ('value' in element && !['password', 'file'].includes(element.type) && element.value != null) {
        parts.push(String(element.value));
      }
      if (element.textContent) parts.push(element.textContent);
      const imgAlt = element.firstElementChild ? element.querySelector('img[alt]')?.getAttribute('alt') : null;
      if (imgAlt) parts.push(imgAlt);
      const joined = parts.join(' ').toLowerCase();
      return joined.includes(filterNeedle) || joined.replace(/\s+/g, ' ').includes(filterNeedle);
    };

    const overflowDeclRe = /(?:^|\s)(?:auto|scroll|overlay|inherit)\b|\bvar\s*\(/i;
    const hasOverflowDecl = style => {
      if (!style) return false;
      const v = (style.getPropertyValue('overflow') || '') + ' ' +
        (style.getPropertyValue('overflow-x') || '') + ' ' +
        (style.getPropertyValue('overflow-y') || '');
      return overflowDeclRe.test(v);
    };

    const splitSelectors = text => {
      const out = [];
      let start = 0, paren = 0, bracket = 0, quote = '';
      for (let i = 0; i < text.length; i++) {
        const ch = text[i];
        if (quote) {
          if (ch === '\\') { i++; continue; }
          if (ch === quote) quote = '';
        } else if (ch === '"' || ch === "'") {
          quote = ch;
        } else if (ch === '(') {
          paren++;
        } else if (ch === ')') {
          if (paren > 0) paren--;
        } else if (ch === '[') {
          bracket++;
        } else if (ch === ']') {
          if (bracket > 0) bracket--;
        } else if (ch === ',' && paren === 0 && bracket === 0) {
          const part = text.slice(start, i).trim();
          if (part) out.push(part);
          start = i + 1;
        }
      }
      const last = text.slice(start).trim();
      if (last) out.push(last);
      return out;
    };

    const resolveNestedSelector = (parentSel, childSel) => {
      if (!parentSel) return childSel;
      const parents = splitSelectors(parentSel);
      const children = splitSelectors(childSel);
      const resolved = [];
      for (const p of parents) {
        for (const c of children) {
          if (c.includes('&')) {
            resolved.push(c.replace(/&/g, ':is(' + p + ')'));
          } else {
            resolved.push(':is(' + p + ') ' + c);
          }
        }
      }
      return resolved.join(', ');
    };

    const getOverflowCache = styleRoot => {
      const sheets = styleRoot.styleSheets ? Array.from(styleRoot.styleSheets) : [];
      const adopted = styleRoot.adoptedStyleSheets ? Array.from(styleRoot.adoptedStyleSheets) : [];
      const allSheets = sheets.concat(adopted);
      const cached = tracker.sheetCache.get(styleRoot);
      if (
        cached &&
        cached.styleVersion === tracker.styleVersion &&
        cached.sheetRefs.length === allSheets.length &&
        cached.sheetRefs.every((s, idx) => s === allSheets[idx] && Boolean(s.disabled) === cached.sheetDisabled[idx])
      ) {
        if (cached.fallback) return cached;
        let rulesUnchanged = true;
        for (let i = 0; i < allSheets.length; i++) {
          if (allSheets[i].disabled) continue;
          try {
            if (allSheets[i].cssRules.length !== cached.sheetRuleCounts[i]) {
              rulesUnchanged = false;
              break;
            }
          } catch {
            rulesUnchanged = false;
            break;
          }
        }
        if (rulesUnchanged) return cached;
      }

      const selectorSet = new Set();
      let fallback = false;
      let hostOverflow = false;
      const sheetRuleCounts = new Array(allSheets.length).fill(0);

      const addSelectorText = selText => {
        if (!selText) return;
        for (const raw of splitSelectors(selText)) {
          if (/:host\b/i.test(raw)) {
            hostOverflow = true;
            continue;
          }
          const cleaned = raw
            .replace(/::[a-zA-Z0-9_-]+(?:\([^)]*\))?/g, '')
            .replace(/:(?:before|after|first-line|first-letter)\b/gi, '')
            .trim();
          if (!cleaned) continue;
          if (cleaned === '*') {
            fallback = true;
            return;
          }
          if (typeof CSS !== 'undefined' && CSS.supports && !CSS.supports('selector(' + cleaned + ')')) continue;
          selectorSet.add(cleaned);
        }
      };

      const walkRules = (rules, parentSel) => {
        for (let i = 0; i < rules.length && !fallback; i++) {
          const rule = rules[i];
          if (!rule) continue;
          if (rule.styleSheet) {
            try {
              const imported = rule.styleSheet.cssRules;
              if (imported) walkRules(imported, '');
            } catch {
              fallback = true;
              return;
            }
            continue;
          }
          const effectiveSel = rule.selectorText
            ? resolveNestedSelector(parentSel, rule.selectorText)
            : parentSel;
          if (rule.style && hasOverflowDecl(rule.style)) {
            addSelectorText(effectiveSel);
            if (fallback) return;
          }
          if (rule.cssRules && rule.cssRules.length) {
            walkRules(rule.cssRules, effectiveSel);
          }
        }
      };

      for (let i = 0; i < allSheets.length && !fallback; i++) {
        const sheet = allSheets[i];
        if (!sheet || sheet.disabled) continue;
        let rules;
        try {
          rules = sheet.cssRules;
        } catch {
          fallback = true;
          break;
        }
        if (rules) {
          sheetRuleCounts[i] = rules.length;
          walkRules(rules, '');
        }
      }

      selectorSet.add('[style*="overflow" i]');
      const selectors = Array.from(selectorSet);
      const entry = {
        styleVersion: tracker.styleVersion,
        sheetRefs: allSheets,
        sheetDisabled: allSheets.map(s => Boolean(s && s.disabled)),
        sheetRuleCounts,
        selectors,
        combinedSelector: selectors.join(','),
        fallback,
        hostOverflow,
        fallbackNodes: null,
        fallbackRevision: -1,
        fallbackViewport: '',
      };
      tracker.sheetCache.set(styleRoot, entry);
      return entry;
    };

    const checkStage3Element = element => {
      if (!element || seen.has(element)) return false;
      if (skipScrollTags.has(element.tagName) || element.namespaceURI === 'http://www.w3.org/2000/svg') return false;
      const role = inferRole(element);
      if (roleSet && !roleSet.has(role.toLowerCase())) return false;
      if (!stage3MatchesFilter(element, role)) return false;
      return scrollable(element) && consider(element);
    };

    const roleSelector = stage3Roles
      ? stage3Roles.flatMap(r => {
          const escaped = r.replace(/\\/g, '\\\\').replace(/"/g, '\\"');
          const out = ['[role="' + escaped + '" i]'];
          if (/^[a-z][a-z0-9-]*$/i.test(r) && !skipScrollTags.has(r.toUpperCase())) out.push(r);
          return out;
        }).join(',')
      : '';

    const querySafe = (root, entry) => {
      try {
        return root.querySelectorAll(entry.combinedSelector);
      } catch {
        const valid = entry.selectors.filter(s => {
          try { root.querySelector(s); return true; } catch { return false; }
        });
        entry.selectors = valid;
        entry.combinedSelector = valid.join(',');
        return entry.combinedSelector ? root.querySelectorAll(entry.combinedSelector) : [];
      }
    };

    const viewportKey = innerWidth + 'x' + innerHeight;
    for (const root of roots) {
      if (elementsTruncated) break;
      const styleRoot = (root instanceof Document || root instanceof ShadowRoot) ? root : root.getRootNode();
      const entry = getOverflowCache(styleRoot);

      if (root === document) {
        if (checkStage3Element(document.scrollingElement)) break;
      } else if (root === scopedRoot && root instanceof Element) {
        if (checkStage3Element(root)) break;
      } else if (root instanceof ShadowRoot && entry.hostOverflow && root.host) {
        if (scopedRoot === document || (scopedRoot && (scopedRoot === root.host || scopedRoot.contains?.(root.host)))) {
          if (checkStage3Element(root.host)) break;
        }
      }

      if (!entry.fallback) {
        for (const element of querySafe(root, entry)) {
          if (checkStage3Element(element)) break;
        }
      } else if (roleSelector) {
        for (const element of root.querySelectorAll(roleSelector)) {
          if (checkStage3Element(element)) break;
        }
      } else {
        if (!entry.fallbackNodes || entry.fallbackRevision !== tracker.revision || entry.fallbackViewport !== viewportKey) {
          const found = [];
          for (const el of styleRoot.querySelectorAll('*')) {
            if (skipScrollTags.has(el.tagName) || el.namespaceURI === 'http://www.w3.org/2000/svg') continue;
            if (!el.firstChild) continue;
            if (scrollable(el)) found.push(el);
          }
          entry.fallbackNodes = found;
          entry.fallbackRevision = tracker.revision;
          entry.fallbackViewport = viewportKey;
        }
        for (const element of entry.fallbackNodes) {
          if (root !== styleRoot && element !== root && !root.contains(element)) continue;
          if (checkStage3Element(element)) break;
        }
      }
    }
  }

  // Stage 4: images with alt text.
  if (!elementsTruncated && (!roleSet || roleSet.has('img'))) {
    for (const root of roots) {
      if (elementsTruncated) break;
      if (root.matches?.('img[alt]') && consider(root)) break;
      for (const element of root.querySelectorAll('img[alt]')) {
        if (consider(element)) break;
      }
    }
  }

  const hasDocBody = scopedRoot === document;
  const bodyText = hasDocBody ? document.body?.innerText : undefined;
  const baseText = hasDocBody ? (bodyText || '') : (scopedRoot?.innerText || '');
  const text = [baseText, ...shadowText].join('\n').trim();
  const challenge = detectChallenge();
  tracker.nodes = nodes;
  tracker.snapshotId = snapshotId || '';
  const stampCache = { boxes: keptBoxes, shadowText, fullDocument: hasDocBody };
  if (hasDocBody) stampCache.textDigest = hashTextDigest(bodyText, shadowText);
  return {
    stamp: tracker.stamp(nodes, stampCache),
    title: document.title,
    text: effectiveMaxText > 0 ? text.slice(0, effectiveMaxText) : '',
    text_truncated: text.length > effectiveMaxText,
    elements,
    elements_truncated: elementsTruncated,
    ...(scope ? { scope_matched: scopeMatched } : {}),
    ...(challenge ? { challenge } : {}),
  };
}`

// ObservationStampJS verifies a cached snapshot's fingerprint on retained nodes.
const ObservationStampJS = `function() {
  const tracker = globalThis[Symbol.for('chrome-control.observation')];
  return tracker && tracker.nodes && tracker.stamp ? tracker.stamp(tracker.nodes) : null;
}`

// ResolveNodeJS resolves a retained DOM node by index from the isolated-world tracker.
const ResolveNodeJS = `function(i) {
  const nodes = globalThis[Symbol.for('chrome-control.observation')]?.nodes;
  const n = nodes && nodes[i];
  return n && n.isConnected ? n : null;
}`

// ClearNodesJS releases retained DOM nodes stored on the isolated-world tracker.
const ClearNodesJS = `function(snapshotId) {
  const tracker = globalThis[Symbol.for('chrome-control.observation')];
  if (tracker && (!snapshotId || tracker.snapshotId === snapshotId)) {
    tracker.nodes = null;
  }
}`

// ScrollDOMJS scrolls the scrollable container under the viewport center or falls back to document.scrollingElement.
const ScrollDOMJS = `function(opts) {
  const x = (opts && opts.x) || 0;
  const y = (opts && opts.y) || 0;
  const canScroll = node => {
    if (!(node instanceof Element)) return false;
    const style = getComputedStyle(node);
    return (y && /auto|scroll/.test(style.overflowY) && node.scrollHeight > node.clientHeight + 1) ||
      (x && /auto|scroll/.test(style.overflowX) && node.scrollWidth > node.clientWidth + 1);
  };
  let node = document.elementFromPoint(innerWidth / 2, innerHeight / 2);
  while (node && !canScroll(node)) node = node.parentElement || node.getRootNode().host;
  node ||= document.scrollingElement;
  if (!node) return { moved: false };
  const before = { x: node.scrollLeft, y: node.scrollTop };
  node.scrollBy({ left: x, top: y, behavior: 'instant' });
  return { tag: node.tagName.toLowerCase(), x: node.scrollLeft, y: node.scrollTop, moved: before.x !== node.scrollLeft || before.y !== node.scrollTop };
}`

// MountAnnotationsJS overlays temporary Set-of-Marks badges over visible retained nodes.
const MountAnnotationsJS = `function(labels) {
  const nodes = globalThis[Symbol.for('chrome-control.observation')]?.nodes || [];
  const existing = document.querySelector('[data-chrome-control-som="1"]');
  if (existing) existing.remove();
  const overlay = document.createElement('div');
  overlay.setAttribute('data-chrome-control-som', '1');
  overlay.style.cssText = 'position:fixed;inset:0;pointer-events:none;z-index:2147483647;overflow:hidden;';
  const palette = ['#e11d48', '#2563eb', '#059669', '#d97706', '#7c3aed', '#0891b2'];
  let count = 0;
  for (let i = 0; i < nodes.length && i < labels.length; i++) {
    const node = nodes[i];
    const label = labels[i];
    if (!node || !node.isConnected) continue;
    const box = node.getBoundingClientRect();
    if (box.width <= 0 || box.height <= 0) continue;
    if (box.bottom <= 0 || box.right <= 0 || box.top >= innerHeight || box.left >= innerWidth) continue;
    if (node.checkVisibility && !node.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true })) continue;
    const color = palette[count % palette.length];
    const outline = document.createElement('div');
    outline.style.cssText = 'position:fixed;left:' + Math.max(0, box.left) + 'px;top:' + Math.max(0, box.top) + 'px;width:' + Math.max(2, Math.min(box.width, innerWidth - Math.max(0, box.left))) + 'px;height:' + Math.max(2, Math.min(box.height, innerHeight - Math.max(0, box.top))) + 'px;border:2px solid ' + color + ';box-sizing:border-box;border-radius:2px;pointer-events:none;';
    const badge = document.createElement('span');
    badge.textContent = label;
    const badgeTop = Math.max(0, box.top - 16);
    const badgeLeft = Math.max(0, Math.min(box.left, innerWidth - 36));
    badge.style.cssText = 'position:fixed;left:' + badgeLeft + 'px;top:' + badgeTop + 'px;background:' + color + ';color:#fff;font:bold 11px/14px monospace;padding:1px 3px;border-radius:2px;pointer-events:none;white-space:nowrap;box-shadow:0 1px 2px rgba(0,0,0,0.4);';
    overlay.appendChild(outline);
    overlay.appendChild(badge);
    count++;
  }
  (document.documentElement || document.body)?.appendChild(overlay);
  return count;
}`

// UnmountAnnotationsJS removes the Set-of-Marks overlay.
const UnmountAnnotationsJS = `function() {
  const existing = document.querySelector('[data-chrome-control-som="1"]');
  if (existing) existing.remove();
}`

// IdentityJS computes a node identity signature used to verify batch targets haven't mutated.
const IdentityJS = `function() {
  const node = this;
  return JSON.stringify({
    tag: node.tagName,
    type: node.getAttribute('type'),
    label: node.getAttribute('aria-label'),
    text: ['BUTTON', 'A', 'SUMMARY'].includes(node.tagName) || node.getAttribute('role') === 'button' ? node.textContent : null,
    value: ['radio', 'checkbox'].includes(node.type) ? node.value : null,
  });
}`

// ResolveActionPointJS scrolls a node into view, verifies visibility/enabled/uncovered/stability,
// and returns frame-local coordinates + covered_by details if occluded.
const ResolveActionPointJS = `async function(checkStabilityMs) {
  const node = this;
  if (!node || !node.isConnected) return { ok: false, reason: 'detached' };
  node.scrollIntoView({ behavior: 'instant', block: 'center', inline: 'center' });
  const describeHit = hit => hit ? {
    tag: hit.tagName.toLowerCase(),
    ...(hit.id ? { id: hit.id } : {}),
    ...(hit.getAttribute?.('role') ? { role: hit.getAttribute('role') } : {}),
    ...((hit.innerText || hit.getAttribute?.('aria-label') || '').trim()
      ? { text: (hit.innerText || hit.getAttribute?.('aria-label') || '').trim().slice(0, 120) }
      : {}),
  } : undefined;
  const measure = () => {
    if (!node.isConnected) return { ok: false, reason: 'detached' };
    if (node.matches(':disabled') || node.closest('[aria-disabled="true"], [inert]')) return { ok: false, reason: 'disabled' };
    if (node.checkVisibility && !node.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true })) return { ok: false, reason: 'hidden' };
    const box = node.getBoundingClientRect();
    if (box.width <= 0 || box.height <= 0) return { ok: false, reason: 'zero_size' };
    const left = Math.max(0, box.left), right = Math.min(innerWidth, box.right);
    const top = Math.max(0, box.top), bottom = Math.min(innerHeight, box.bottom);
    if (right <= left || bottom <= top) return { ok: false, reason: 'outside_viewport' };
    const x = (left + right) / 2, y = (top + bottom) / 2;
    let hit = document.elementFromPoint(x, y);
    while (hit?.shadowRoot) {
      const child = hit.shadowRoot.elementFromPoint(x, y);
      if (!child || child === hit) break;
      hit = child;
    }
    if (!hit || !(hit === node || node.contains(hit))) return { ok: false, reason: 'covered', covered_by: describeHit(hit) };
    return { ok: true, x, y, left: box.left, top: box.top, width: box.width, height: box.height };
  };
  const first = measure();
  if (!first.ok) return first;
  if (checkStabilityMs > 0) {
    await new Promise(resolve => setTimeout(resolve, checkStabilityMs));
    const second = measure();
    if (!second.ok) return second;
    const stable = ['x', 'y', 'left', 'top', 'width', 'height'].every(key => Math.abs(first[key] - second[key]) <= 0.5);
    return stable ? second : { ok: false, reason: 'moving' };
  }
  return first;
}`

// FillElementJS sets an input/textarea/contenteditable value cleanly and dispatches input/change events.
const FillElementJS = `function(value) {
  const node = this;
  if (!node || !node.isConnected || node.matches(':disabled') || node.closest('[aria-disabled="true"], [inert]')) {
    return { ok: false, reason: 'not_actionable' };
  }
  node.scrollIntoView({ behavior: 'instant', block: 'center', inline: 'center' });
  node.focus();
  if (node.isContentEditable) {
    node.textContent = value;
  } else if (node.tagName === 'TEXTAREA' || node.tagName === 'INPUT') {
    const proto = node.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set;
    if (setter) setter.call(node, value);
    else node.value = value;
  } else {
    return { ok: false, reason: 'not_fillable' };
  }
  node.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: value }));
  node.dispatchEvent(new Event('change', { bubbles: true }));
  return { ok: true };
}`

// SelectOptionJS selects one or more options on a <select> element by value or visible label.
const SelectOptionJS = `function(wanted) {
  const node = this;
  if (!node || !node.isConnected || node.tagName !== 'SELECT' || node.matches(':disabled')) {
    return { ok: false, reason: 'not_actionable' };
  }
  const set = new Set(wanted);
  let any = false;
  for (const option of Array.from(node.options)) {
    const hit = set.has(option.value) || set.has(option.label) || set.has((option.textContent || '').trim());
    option.selected = hit;
    if (hit) {
      any = true;
      if (!node.multiple) break;
    }
  }
  if (any) {
    node.dispatchEvent(new Event('input', { bubbles: true }));
    node.dispatchEvent(new Event('change', { bubbles: true }));
  }
  return { ok: any, reason: any ? '' : 'option_not_found' };
}`

// UploadFilesJS attaches base64-encoded file payloads to an <input type="file"> using DataTransfer.
const UploadFilesJS = `function(files) {
  const node = this;
  if (!node || !node.isConnected || node.tagName !== 'INPUT' || node.type !== 'file') {
    return { ok: false, reason: 'not_file_input' };
  }
  const dt = new DataTransfer();
  for (const f of files) {
    const bin = atob(f.base64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    dt.items.add(new File([bytes], f.name, { type: f.mimeType || 'application/octet-stream' }));
  }
  node.files = dt.files;
  node.dispatchEvent(new Event('input', { bubbles: true }));
  node.dispatchEvent(new Event('change', { bubbles: true }));
  return { ok: true, count: node.files.length };
}`

// WaitForCheckJS checks a single poll of wait_for conditions (text, text_absent, url, selector/state).
const WaitForCheckJS = `function(cond) {
` + queryShadowSelectorJS + `
` + collectShadowRootsJS + `
` + shadowRootTextJS + `
  const { text, text_absent, url, selector, state = 'visible' } = cond || {};
  if (url !== undefined && !location.href.includes(url)) return false;

  const waitKey = Symbol.for('chrome-control.wait');
  const getTracker = () => {
    const tracker = globalThis[waitKey] ||= { shadowDirty: true, hasShadow: false, textDirty: true, textLower: null, missCache: new Set(), observer: null };
    const applyRecords = (records) => {
      for (let i = 0; i < records.length; i++) {
        const type = records[i].type;
        if (type === 'childList') {
          tracker.shadowDirty = true;
          tracker.textDirty = true;
          tracker.textLower = null;
          tracker.missCache.clear();
        } else if (type === 'characterData') {
          tracker.textDirty = true;
          tracker.textLower = null;
          tracker.missCache.clear();
        }
      }
    };
    if (!tracker.observer) {
      tracker.observer = new MutationObserver(applyRecords);
      tracker.observer.observe(document, { subtree: true, childList: true, characterData: true });
    } else {
      const pending = tracker.observer.takeRecords();
      if (pending.length) applyRecords(pending);
    }
    return tracker;
  };

  const hasShadowRoots = () => {
    const tracker = getTracker();
    if (tracker.shadowDirty) {
      tracker.hasShadow = false;
      for (const el of document.querySelectorAll('*')) {
        if (el.shadowRoot) {
          tracker.hasShadow = true;
          break;
        }
      }
      tracker.shadowDirty = false;
    }
    return tracker.hasShadow;
  };

  const queryShadow = (sel) => queryShadowSelector(sel, hasShadowRoots);

  const isNodeVisible = (node) => {
    const box = node.getBoundingClientRect();
    return !!(box.width && box.height &&
      (node.checkVisibility ? node.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }) : getComputedStyle(node).display !== 'none'));
  };

  if (selector) {
    const node = queryShadow(selector);
    if (state === 'attached') {
      if (!node) return false;
    } else if (state === 'hidden') {
      if (node && isNodeVisible(node)) return false;
    } else {
      if (!node || !isNodeVisible(node)) return false;
      if (state === 'enabled' && (node.matches(':disabled') || node.closest('[aria-disabled="true"],[inert]'))) return false;
    }
  }

  if (text === undefined && text_absent === undefined) return true;

  const lightMayContain = (target) => {
    if (!target) return true;
    const tracker = getTracker();
    if (!tracker.textDirty && tracker.missCache.has(target)) return false;
    const tokens = target.toLowerCase().trim().split(/\s+/).filter(Boolean);
    if (tracker.textDirty || tracker.textLower === null) {
      tracker.textLower = (document.body?.textContent || '').toLowerCase();
      tracker.textDirty = false;
    }
    if (!tokens.length) return tracker.textLower.length > 0;
    for (let i = 0; i < tokens.length; i++) {
      if (!tracker.textLower.includes(tokens[i])) {
        if (tracker.missCache.size < 64) tracker.missCache.add(target);
        return false;
      }
    }
    return true;
  };

  let lightInner;
  const getLightInner = () => {
    if (lightInner === undefined) lightInner = document.body?.innerText || '';
    return lightInner;
  };

  let shadowText;
  const getShadowText = () => {
    if (shadowText !== undefined) return shadowText;
    shadowText = collectShadowRoots(document).slice(1).map(shadowRootText).join('\n');
    return shadowText;
  };

  const hasText = (target) => {
    if (target === '') return true;
    if (lightMayContain(target) && getLightInner().includes(target)) return true;
    if (!hasShadowRoots()) return false;
    const st = getShadowText();
    if (st.includes(target)) return true;
    if (target.includes('\n')) return (getLightInner() + '\n' + st).includes(target);
    return false;
  };

  if (text !== undefined && !hasText(text)) return false;
  if (text_absent !== undefined && hasText(text_absent)) return false;
  return true;
}`

// QuerySelectorJS finds the first matching element in document or open shadow roots.
const QuerySelectorJS = `function(selector) {
` + queryShadowSelectorJS + `
  try {
    return queryShadowSelector(selector);
  } catch (e) {
    throw new Error('INVALID_SELECTOR: ' + (e && e.message ? e.message : String(e)));
  }
}`
