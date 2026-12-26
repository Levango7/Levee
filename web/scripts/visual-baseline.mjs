// visual-baseline.mjs — pixel regression gate for the console's key screens.
//
// WHY: browser-check asserts DOM, geometry and behaviour, and the unit tests
// assert rendered structure. Neither sees a purely visual regression — a font
// falling back, a spacing token drifting, a colour contrast change — that
// leaves every assertion green. This script screenshots a small, deliberately
// stable set of screens and compares them against committed baselines with
// pixelmatch.
//
// DETERMINISM: rendering depends on the browser binary and the OS font stack,
// so the baseline belongs to ONE environment: the `chrome on ubuntu-latest` CI
// leg, which installs a PINNED Chrome for Testing build and passes its path via
// CHROME_PATH (see ci.yml browser-check job). To remove the remaining clock
// dependence the page clock is frozen at FIXED_NOW via evaluateOnNewDocument,
// the timezone is overridden to UTC over CDP, CSS animations/transitions are
// disabled before any script runs, and the viewport is fixed at 1440x900 at
// deviceScaleFactor 1. Only that one CI leg runs the check; the other three
// browser-check legs keep their assertion-only behaviour.
//
// USAGE (the mock gateway + vite dev server must already be up — CI runs this
// inside the same shell step as browser-check, so both are alive):
//
//   BASE_URL=http://127.0.0.1:5173 MOCK_URL=http://127.0.0.1:4599 \
//     node scripts/visual-baseline.mjs
//   ... --update     write screenshots into the baseline dir instead of comparing
//
// BOOTSTRAP / REFRESH: in check mode a missing baseline is a FAILURE, but the
// captured PNG is still copied to ${SHOT_DIR}/visual/<name>.png — the job's
// existing "upload browser-check screenshots" step (if: always()) carries it
// out as an artifact, so a new environment's baselines can be seeded by
// committing what the first run captured. Intentional UI changes refresh the
// baselines the same way (run on the canonical leg with `--update`, then commit
// visual-baseline/*.png + manifest.json). The pixel gate is meaningful only
// with the pinned browser: the manifest records the Chrome version that
// produced it and a mismatch is reported.
import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { execSync } from 'node:child_process'
import { createRequire } from 'node:module'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { setTimeout as sleep } from 'node:timers/promises'

import { PNG } from 'pngjs'
import pixelmatch from 'pixelmatch'

const HERE = dirname(fileURLToPath(import.meta.url))
const BASELINE_DIR = process.env.VISUAL_BASELINE_DIR || resolve(HERE, '..', 'visual-baseline')
const SHOT_DIR = resolve(process.cwd(), process.env.SHOT_DIR || '.browser-shots')
const BASE = process.env.BASE_URL || 'http://127.0.0.1:5173'
const MOCK = process.env.MOCK_URL || 'http://127.0.0.1:4599'
const UPDATE = process.argv.includes('--update')
const REQUIRED = process.env.VISUAL_BASELINE_REQUIRE === '1'
// 1500px (~0.12% of 1440x900) absorbs headless-Chrome anti-aliasing jitter
// between two runs of the same pinned binary (observed 0–570px across the six
// screens) while still catching layout shifts or copy changes, which move
// thousands of pixels.
const MAX_DIFF_PIXELS = Number(process.env.VISUAL_MAX_DIFF_PIXELS || '1500')
const SETTLE_DEADLINE_MS = Number(process.env.VISUAL_SETTLE_MS || '30000')
const VIEWPORT = { width: 1440, height: 900 }

// Frozen clock: pages that format timestamps or derive "today" labels must see
// the same instant on every run. Explicit dates in mock data are unaffected.
const FIXED_NOW = process.env.VISUAL_NOW || '2026-01-15T09:30:00Z'
const FIXED_NOW_MS = Date.parse(FIXED_NOW)

// A deliberately small, stable set. Each entry waits for a selector that only
// exists once the page's data has rendered.
const TARGETS = [
  { name: 'changes', path: '/changes', waitFor: '.el-table__row' },
  { name: 'change-detail', path: '/changes/run-1000', waitFor: '.detail' },
  { name: 'approval', path: '/approval', waitFor: '.el-table__row' },
  { name: 'audit', path: '/audit', waitFor: '.levee-page' },
  { name: 'cluster', path: '/cluster', waitFor: '.levee-page' },
  { name: 'conversation', path: '/conversation', waitFor: '.sessions' },
]

const CHROME_CANDIDATES = [
  '/usr/bin/google-chrome',
  '/usr/bin/google-chrome-stable',
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
  'C:/Program Files/Google/Chrome/Application/chrome.exe',
  'C:/Program Files (x86)/Google/Chrome/Application/chrome.exe',
]

function resolveChrome() {
  if (process.env.CHROME_PATH) {
    return existsSync(process.env.CHROME_PATH) ? process.env.CHROME_PATH : ''
  }
  for (const p of CHROME_CANDIDATES) {
    if (existsSync(p)) return p
  }
  return ''
}

async function loadPuppeteer() {
  const require = createRequire(import.meta.url)
  const normalise = (p) => p.split(String.fromCharCode(92)).join('/')
  const parentOfNodeModules = (p) => (p.endsWith('/node_modules') ? p.slice(0, -'/node_modules'.length) : p)
  const candidates = [resolve('.'), process.cwd()]
  try {
    candidates.push(parentOfNodeModules(normalise(execSync('npm root -g', { encoding: 'utf8' }).trim())))
  } catch {
    /* npm not on PATH */
  }
  for (const root of candidates) {
    try {
      const entry = require.resolve('puppeteer-core', { paths: [root] })
      return await import(pathToFileURL(entry).href)
    } catch {
      /* try the next root */
    }
  }
  return null
}

const failures = []
const notes = []
function check(name, ok, detail) {
  if (ok) {
    console.log(`  ok   ${name}${detail ? ' — ' + detail : ''}`)
  } else {
    console.log(`  FAIL ${name}${detail ? ' — ' + detail : ''}`)
    failures.push(name)
  }
}

if (typeof pixelmatch !== 'function' && typeof pixelmatch.default === 'function') {
  // ESM/CJS interop: some bundlers hand back { default }.
  globalThis.__pixelmatch = pixelmatch.default
}
const pixelDiff = typeof pixelmatch === 'function' ? pixelmatch : globalThis.__pixelmatch

async function waitSettled(page, target) {
  const deadline = Date.now() + SETTLE_DEADLINE_MS
  while (Date.now() < deadline) {
    let ready = false
    try {
      ready = await page.evaluate((sel) => {
        const s = window.__vb
        const el = document.querySelector(sel)
        if (!s || !el) return false
        const quiet = performance.now() - s.last >= 400
        return s.inflight === 0 && quiet && document.fonts.status === 'loaded'
      }, target.waitFor)
    } catch {
      ready = false
    }
    if (ready) return true
    await sleep(80)
  }
  notes.push(`settle timeout at ${target.path}`)
  return false
}

const instrument = () => {
  window.__vb = { inflight: 0, last: performance.now() }
  new MutationObserver(() => {
    window.__vb.last = performance.now()
  }).observe(document, { subtree: true, childList: true, characterData: true, attributes: true })
  const counted = (u) => String(u).includes('/api') && !u.includes('/alerts/stream') && !/\/events(\?|$)/.test(String(u))
  const start = () => {
    window.__vb.inflight++
    window.__vb.last = performance.now()
  }
  const end = () => {
    window.__vb.inflight = Math.max(0, window.__vb.inflight - 1)
    window.__vb.last = performance.now()
  }
  const xhrOpen = XMLHttpRequest.prototype.open
  XMLHttpRequest.prototype.open = function () {
    if (counted(arguments[1])) {
      start()
      this.addEventListener('loadend', end)
    }
    return xhrOpen.apply(this, arguments)
  }
  const nativeFetch = window.fetch
  window.fetch = function (u) {
    if (!counted(u)) return nativeFetch.apply(this, arguments)
    start()
    return nativeFetch.apply(this, arguments).then(
      (r) => {
        end()
        return r
      },
      (e) => {
        end()
        throw e
      },
    )
  }
}

const pageCss = `
*, *::before, *::after {
  animation: none !important;
  transition: none !important;
  caret-color: transparent !important;
  scroll-behavior: auto !important;
}
`

async function capture(browser, target) {
  const page = await browser.newPage()
  try {
    await page.setViewport({ ...VIEWPORT, deviceScaleFactor: 1 })
    const client = await page.createCDPSession()
    try {
      await client.send('Emulation.setTimezoneOverride', { timezoneId: 'UTC' })
    } catch {
      /* older protocols: leave the host timezone */
    }
    await page.evaluateOnNewDocument(instrument)
    await page.evaluateOnNewDocument(
      (fixedMs, css) => {
        const NativeDate = Date
        class FrozenDate extends NativeDate {
          constructor(...args) {
            if (args.length === 0) super(fixedMs)
            else super(...args)
          }
          static now() {
            return fixedMs
          }
        }
        window.Date = FrozenDate
        localStorage.setItem('levee.token', 'visual-baseline')
        const inject = () => {
          const s = document.createElement('style')
          s.textContent = css
          ;(document.head || document.documentElement).appendChild(s)
        }
        if (document.documentElement) inject()
        else document.addEventListener('DOMContentLoaded', inject, { once: true })
      },
      FIXED_NOW_MS,
      pageCss,
    )
    await page.goto(BASE + target.path, { waitUntil: 'domcontentloaded', timeout: 30_000 })
    await waitSettled(page, target)
    // Freeze the final frame: wait for fonts and two animation frames.
    await page.evaluate(() => document.fonts.ready)
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))))
    const buf = await page.screenshot({
      type: 'png',
      clip: { x: 0, y: 0, width: VIEWPORT.width, height: VIEWPORT.height },
    })
    return { buf }
  } finally {
    await page.close()
  }
}

function readPng(buf) {
  // puppeteer hands back a plain Uint8Array in recent versions while pngjs
  // calls Buffer methods on it; Buffer.from() normalises both inputs.
  return PNG.sync.read(Buffer.isBuffer(buf) ? buf : Buffer.from(buf))
}

async function main() {
  const puppeteer = await loadPuppeteer()
  const chrome = resolveChrome()
  if (!puppeteer || !chrome) {
    const msg = !puppeteer ? 'puppeteer-core not found' : 'no Chrome found (set CHROME_PATH)'
    if (REQUIRED) {
      console.error('visual-baseline: ' + msg)
      process.exit(1)
    }
    console.log('visual-baseline: ' + msg + ' — skipping')
    process.exit(0)
  }

  console.log(`visual-baseline: chrome=${chrome}`)
  const browser = await puppeteer.default.launch({
    executablePath: chrome,
    timeout: 90_000,
    args: ['--no-sandbox', '--headless=new', '--disable-dev-shm-usage', '--hide-scrollbars', '--force-color-profile=srgb'],
  })

  const actualDir = join(SHOT_DIR, 'visual')
  mkdirSync(actualDir, { recursive: true })
  if (UPDATE) mkdirSync(BASELINE_DIR, { recursive: true })

  const chromeVersion = await browser.version()
  console.log(`visual-baseline: browser=${chromeVersion}`)

  if (!UPDATE) {
    const manifestPath = join(BASELINE_DIR, 'manifest.json')
    if (existsSync(manifestPath)) {
      try {
        const manifest = JSON.parse(readFileSync(manifestPath, 'utf8'))
        if (manifest.chrome_version && manifest.chrome_version !== chromeVersion) {
          notes.push(`baseline was captured on ${manifest.chrome_version}; running ${chromeVersion}`)
        }
      } catch (e) {
        notes.push(`manifest.json unreadable: ${e}`)
      }
    }
  }

  const rendered = []
  for (const target of TARGETS) {
    let result
    try {
      result = await capture(browser, target)
    } catch (e) {
      check(`visual ${target.name}`, false, `capture failed: ${e && e.message ? e.message : e}`)
      continue
    }
    rendered.push(target)
    const actualPath = join(actualDir, `${target.name}.png`)
    writeFileSync(actualPath, result.buf)
    console.log(`  captured ${target.name} (${result.buf.length} bytes) -> ${actualPath}`)

    if (UPDATE) {
      writeFileSync(join(BASELINE_DIR, `${target.name}.png`), result.buf)
      check(`visual ${target.name}`, true, 'baseline updated')
      continue
    }

    const baselinePath = join(BASELINE_DIR, `${target.name}.png`)
    if (!existsSync(baselinePath)) {
      // Missing baseline fails the gate, but the captured PNG is already in
      // SHOT_DIR so the always()-uploaded artifact can seed the baseline.
      check(`visual ${target.name}`, false, `baseline missing: ${baselinePath} (captured ${actualPath}; commit it as the baseline)`)
      continue
    }
    const actual = readPng(result.buf)
    const baseline = readPng(readFileSync(baselinePath))
    if (actual.width !== baseline.width || actual.height !== baseline.height) {
      check(`visual ${target.name}`, false, `size mismatch actual=${actual.width}x${actual.height} baseline=${baseline.width}x${baseline.height}`)
      continue
    }
    const diff = new PNG({ width: actual.width, height: actual.height })
    const diffPixels = pixelDiff(actual.data, baseline.data, diff.data, actual.width, actual.height, { threshold: 0.1 })
    const total = actual.width * actual.height
    const pct = ((diffPixels / total) * 100).toFixed(4)
    const ok = diffPixels <= MAX_DIFF_PIXELS
    const diffPath = join(actualDir, `${target.name}.diff.png`)
    if (!ok) writeFileSync(diffPath, PNG.sync.write(diff))
    check(`visual ${target.name}`, ok, `diff=${diffPixels}px of ${total} (${pct}%), allowed=${MAX_DIFF_PIXELS}` + (ok ? '' : ` diff-image=${diffPath}`))
  }

  await browser.close()

  if (UPDATE) {
    const manifest = {
      generated_at: new Date().toISOString(),
      chrome_version: chromeVersion,
      viewport: VIEWPORT,
      timezone: 'UTC',
      fixed_now: FIXED_NOW,
      targets: rendered.map((t) => ({ name: t.name, path: t.path, wait_for: t.waitFor })),
    }
    writeFileSync(join(BASELINE_DIR, 'manifest.json'), JSON.stringify(manifest, null, 2) + '\n')
    console.log(`visual-baseline: wrote ${rendered.length} baseline(s) to ${BASELINE_DIR}`)
  }

  for (const n of notes) console.log(`  NOTE ${n}`)
  if (UPDATE) {
    if (failures.length > 0) {
      console.error(`visual-baseline: FAILED (update mode) — ${failures.join(', ')}`)
      process.exit(1)
    }
    console.log('visual-baseline: PASSED (update mode)')
    return
  }
  if (failures.length > 0) {
    console.error(`visual-baseline: FAILED (${failures.length} target(s): ${failures.join(', ')})`)
    process.exit(1)
  }
  console.log(`visual-baseline: PASSED (${rendered.length} screens)`)
}

main().catch((err) => {
  console.error('visual-baseline: fatal:', err)
  process.exit(1)
})
