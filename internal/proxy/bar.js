// The bar of Bento in the pages of an environment. It runs beside the code of a
// branch, so it knows no secret and sends nothing: a comment is written in a
// window of Bento, which this script only opens.
(() => {
  document.currentScript?.remove()
  const hidden = 'bento-bar-hidden'
  const stored = (write) => {
    try {
      return write ? sessionStorage.setItem(hidden, '1') : sessionStorage.getItem(hidden)
    } catch { /* storage is blocked: the bar is back with the next page */ }
  }
  // End-to-end tests see the page as it is.
  if (navigator.webdriver || window.top !== window || stored()) return

  const css = `
    :host { all: initial !important; position: fixed !important; inset: auto 0 max(12px, env(safe-area-inset-bottom)) 0 !important; width: fit-content !important;
      max-width: calc(100vw - 16px) !important; margin: 0 auto !important; padding: 0 !important; border: 0 !important; background: none !important; overflow: visible !important;
      display: block !important; z-index: 2147483647 !important; color-scheme: dark !important; font: 500 13px/20px ui-sans-serif, system-ui, sans-serif !important; color: #f4f4f5 !important; }
    @media print { :host { display: none !important } }
    [hidden] { display: none !important }
    .bar, .list { background: #18181b; border: 1px solid #3f3f46; box-shadow: 0 8px 24px rgb(0 0 0 / .28); }
    .bar { display: flex; align-items: center; gap: 2px; padding: 4px; border-radius: 12px; }
    a, button { all: unset; box-sizing: border-box; display: flex; align-items: center; gap: 6px; min-height: 32px; padding: 0 10px; border-radius: 8px; cursor: pointer; white-space: nowrap; }
    a:hover, button:hover { background: #3f3f46 }
    a:focus-visible, button:focus-visible { outline: 2px solid #9ae600; outline-offset: 1px }
    .env { min-width: 0 } .env span { overflow: hidden; text-overflow: ellipsis }
    .main { background: #9ae600; color: #18181b } .main:hover { background: #bbf451 }
    .hint { padding: 0 10px }
    .icon { padding: 0; width: 32px; justify-content: center }
    svg { flex: none; width: 16px; height: 16px }
    .list { position: absolute; bottom: calc(100% + 8px); left: 0; right: 0; margin: 0 auto; width: max-content; min-width: 100%; max-width: calc(100vw - 16px); box-sizing: border-box; padding: 4px; border-radius: 12px; }
    .list a { display: block; padding: 6px 10px; overflow: hidden; text-overflow: ellipsis } .list small { display: block; font-size: 12px; color: #a1a1aa }
    .mark { position: fixed; pointer-events: none; box-sizing: border-box; border: 2px solid #7ccf00; border-radius: 4px; background: rgb(124 207 0 / .12); box-shadow: 0 0 0 1px #18181b }
    @media (max-width: 480px) { .count { display: none } .env { max-width: 34vw } }`

  const el = (tag, props = {}, ...children) => {
    const { class: name, ...rest } = props
    const node = Object.assign(document.createElement(tag), rest)
    if (name) node.className = name
    node.append(...children)
    return node
  }
  const icon = (...paths) => {
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg')
    for (const [k, v] of Object.entries({ viewBox: '0 0 16 16', fill: 'none', stroke: 'currentColor', 'stroke-width': '1.6', 'stroke-linecap': 'round', 'stroke-linejoin': 'round', 'aria-hidden': 'true' })) svg.setAttribute(k, v)
    for (const [d, attributes = {}] of paths) {
      const path = document.createElementNS(svg.namespaceURI, 'path')
      for (const [k, v] of Object.entries({ d, ...attributes })) path.setAttribute(k, v)
      svg.append(path)
    }
    return svg
  }
  const logo = () => icon(
    ['M3.3 1a1.3 1.3 0 0 1 1.3 1.3V5h5.9A3.5 3.5 0 0 1 14 8.5v3a3.5 3.5 0 0 1-3.5 3.5h-5A3.5 3.5 0 0 1 2 11.5V2.3A1.3 1.3 0 0 1 3.3 1z', { fill: 'currentColor', stroke: 'none' }],
    ['M5.8 7.6h4.4a1.2 1.2 0 0 1 1.2 1.2v2.4a1.2 1.2 0 0 1-1.2 1.2H5.8a1.2 1.2 0 0 1-1.2-1.2V8.8a1.2 1.2 0 0 1 1.2-1.2z', { fill: '#7ccf00', stroke: 'none' }])

  // describe names an element the way a person would find it again. It leaves out
  // what somebody typed.
  const cut = (text, n) => (text.length > n ? text.slice(0, n - 1) + '…' : text)
  const meant = (e) => e?.closest('a,button,input,select,textarea,summary,label,[role],[data-testid],h1,h2,h3,h4,h5,h6') ?? e
  function describe(e) {
    const id = e.id ? '#' + e.id : e.dataset?.testid ? `[data-testid=${e.dataset.testid}]` : ''
    const field = /^(input|select|textarea)$/.test(e.localName)
    const words = e.getAttribute('aria-label') || (field ? e.labels?.[0]?.textContent || e.placeholder || e.name : e.textContent) || e.getAttribute('alt') || ''
    const text = cut(words.replace(/\s+/g, ' ').trim(), 60)
    return cut(e.localName + id, 100) + (text ? ` "${text}"` : '')
  }

  function show(facts) {
    const host = document.createElement('bento-bar')
    const root = host.attachShadow({ mode: 'closed' })
    const sheet = new CSSStyleSheet()
    sheet.replaceSync(css)
    root.adoptedStyleSheets = [sheet]
    host.popover = 'manual' // above the dialogs of the page

    const mark = el('div', { class: 'mark', hidden: true })
    const pulls = facts.pulls ?? []
    const list = el('div', { class: 'list', id: 'pulls', hidden: true }, ...pulls.map((p) =>
      el('a', { ...(p.url && { href: p.url }), target: '_blank', rel: 'noopener' }, p.title, el('small', {}, p.name))))
    const count = el('button', { class: 'count', type: 'button', hidden: !pulls.length, ariaExpanded: 'false', onclick: () => toggle(list.hidden) },
      pulls.length === 1 ? '1 pull request' : `${pulls.length} pull requests`)
    const toggle = (open) => {
      list.hidden = !open
      count.ariaExpanded = String(open)
    }
    const comment = el('button', { class: 'main', type: 'button', hidden: !facts.comment, title: 'Alt+Shift+C', onclick: () => pick(true) },
      icon(['M2.5 3.5h11v8h-6l-3 2.5v-2.5h-2z']), 'Comment')
    const close = el('button', { class: 'icon', type: 'button', ariaLabel: 'Hide the Bento bar in this tab', title: 'Hide in this tab', onclick: () => { stored(true); stop.abort(); host.remove() } }, icon(['M4 4l8 8M12 4l-8 8']))
    const rest = el('div', { class: 'bar', role: 'region', ariaLabel: 'Bento' },
      el('a', { class: 'env', href: facts.dashboard, target: '_blank', rel: 'noopener', title: `Open ${facts.environment} in Bento` }, logo(), el('span', {}, facts.environment)), count, comment, close)

    const words = el('span', { class: 'hint', role: 'status' })
    const whole = el('button', { type: 'button', onclick: () => write('') }, 'Whole page')
    const again = el('a', { class: 'main', target: 'bento-comment', hidden: true, onclick: () => pick(false) }, 'Write the comment')
    const cancel = el('button', { type: 'button', onclick: () => { pick(false); mark.hidden = true } }, 'Cancel')
    const picker = el('div', { class: 'bar', hidden: true }, words, whole, again, cancel)
    root.append(mark, list, rest, picker)
    document.documentElement.append(host)
    const raise = () => {
      try {
        if (host.matches(':popover-open')) host.hidePopover()
        host.showPopover()
      } catch { /* an old browser: the z-index has to do */ }
    }
    raise()

    const stop = new AbortController()
    let picking
    let under
    function pick(on) {
      picking?.abort()
      picking = undefined
      rest.hidden = on
      picker.hidden = !on
      if (!on) return
      toggle(false)
      raise()
      mark.hidden = whole.hidden = false
      again.hidden = true
      frame(undefined)
      words.textContent = 'Pick an element'
      picking = new AbortController()
      const listen = (type, work) => window.addEventListener(type, work, { capture: true, passive: false, signal: picking.signal })
      const mine = (e) => e.composedPath().includes(host)
      const swallow = (e) => {
        if (mine(e)) return false
        e.preventDefault()
        e.stopImmediatePropagation()
        return true
      }
      const over = (e) => frame(mine(e) ? undefined : meant(e.composedPath().find((n) => n instanceof Element)))
      for (const type of ['pointerdown', 'mousedown', 'mouseup', 'click', 'auxclick', 'dblclick']) listen(type, (e) => { if (swallow(e) && type === 'pointerdown') over(e) })
      listen('pointermove', over)
      // Not the click, which a disabled button does not get.
      listen('pointerup', (e) => {
        if (!swallow(e) || e.button !== 0 || !under) return
        const chosen = under
        // The click of this press must not reach the page either.
        const late = new AbortController()
        window.addEventListener('click', (c) => { if (!mine(c)) { c.preventDefault(); c.stopImmediatePropagation() } }, { capture: true, signal: late.signal })
        setTimeout(() => late.abort(), 300)
        write(describe(chosen))
      })
      listen('scroll', () => frame(under))
    }
    function frame(e) {
      under = e === document.documentElement || e === document.body ? undefined : e
      const box = under?.getBoundingClientRect()
      mark.hidden = !box
      if (box) Object.assign(mark.style, { left: box.left - 3 + 'px', top: box.top - 3 + 'px', width: box.width + 6 + 'px', height: box.height + 6 + 'px' })
    }
    // write opens the window of Bento. The mark stays, so that a picture of this
    // tab shows what is meant, until somebody uses the page again.
    function write(element) {
      const url = new URL(facts.comment)
      const path = location.pathname + location.search + (/^#!?\//.test(location.hash) ? location.hash : '') // any other hash may hold a token
      for (const [k, v] of Object.entries({ path, element, w: innerWidth, h: innerHeight })) url.searchParams.set(k, v)
      if (!element) frame(undefined)
      const place = `width=520,height=720,left=${Math.max(0, screenX + outerWidth - 560)},top=${Math.max(0, screenY + 80)}`
      const opened = window.open(url, 'bento-comment', 'popup,' + place)
      picking?.abort()
      if (opened) {
        pick(false)
      } else {
        words.textContent = 'Window blocked'
        whole.hidden = true
        again.href = url
        again.hidden = false
      }
      setTimeout(() => {
        const once = new AbortController()
        for (const type of ['pointerdown', 'keydown', 'scroll', 'resize']) window.addEventListener(type, () => { once.abort(); if (!picking) mark.hidden = true }, { capture: true, signal: once.signal })
      }, 400)
    }

    window.addEventListener('keydown', (e) => {
      if (facts.comment && e.altKey && e.shiftKey && e.code === 'KeyC') {
        e.preventDefault()
        pick(true)
      } else if (e.key === 'Escape' && (!picker.hidden || !list.hidden)) {
        e.preventDefault()
        e.stopImmediatePropagation()
        if (picker.hidden) toggle(false)
        else cancel.click()
      }
    }, { capture: true, signal: stop.signal })
    window.addEventListener('pointerdown', (e) => { if (!e.composedPath().includes(host)) toggle(false) }, { capture: true, signal: stop.signal })
  }

  // After the page has started, so that a framework finds the document it expects.
  const begin = async () => {
    try {
      const res = await fetch('/.bento/bar', { headers: { Accept: 'application/json' } })
      if (res.ok) show(await res.json())
    } catch { /* a page works without the bar */ }
  }
  if (document.readyState === 'complete') setTimeout(begin)
  else window.addEventListener('load', () => setTimeout(begin))
})()
