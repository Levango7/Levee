// browser-check.mjs — the console's browser-level checks.
//
// WHY THIS EXISTS: the unit tests run without a response body and without a
// layout engine, so the behaviour that lives in REACTING to a payload has never
// been covered: a 403 that must not render as "no data", a trend whose legend
// order must match the stack, a day boundary that must follow the operator's
// clock, a 300-host map whose DOM must stay flat. Those are exactly the
// properties that regress silently — a screenshot would show them, but nobody
// takes screenshots in CI.
//
// So this is assertion-driven, not screenshot-driven: it drives a real Chrome
// against the dev server (wired to the committed mock gateway) and asserts DOM,
// geometry and behaviour. `--shots` additionally writes PNGs to
// web/.browser-shots/ for a human to look at.
//
// Usage:
//   npm run test:browser            # assertions only
//   npm run test:browser -- --shots # also write screenshots
//
// Runs against Chrome (default) or Firefox (BROWSER_CHECK_BROWSER=firefox).
//
// Why a browser axis exists at all: the console's behaviour used to be verified
// in exactly one engine, and "it works in Chrome" was quietly standing in for
// "it works in a browser" on a page whose contract is CSS custom properties,
// Vue 3 transitions and Element Plus components. A 2026-10-24 probe answered the
// only question that mattered first — both GitHub runners (ubuntu-latest and
// windows-latest) ship Firefox and puppeteer launches it headless, so no
// installation step is needed (ubuntu: firefox 157.0, windows: 158.0.1). This
// adds the second engine; it does not replace Chrome.
//
// BROWSER_CHECK_REQUIRE=1 turns every "cannot run" into a failure — that is
// what CI sets, so a missing driver cannot silently pass a green build. Locally
// the default stays skip-and-tell: these are an additional gate, not a
// replacement for the unit tests.
import { spawn, execSync } from 'node:child_process'
import { existsSync, mkdirSync } from 'node:fs'
import { setTimeout as sleep } from 'node:timers/promises'
import { createRequire } from 'node:module'
import { pathToFileURL } from 'node:url'
import { runNarrowGeometryChecks } from './narrow-geometry-check.mjs'

// Candidate paths, in order. The Linux ones come first because CI runs there;
// the Windows default is this repo's own machine.
const BROWSER_CANDIDATES = {
  chrome: [
    '/usr/bin/google-chrome',
    '/usr/bin/google-chrome-stable',
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
    'C:/Program Files/Google/Chrome/Application/chrome.exe',
    'C:/Program Files (x86)/Google/Chrome/Application/chrome.exe',
  ],
  // ubuntu-latest ships /usr/bin/firefox AND /usr/lib/firefox/firefox; the
  // former is the snap launcher and is what the probe drove successfully.
  firefox: [
    '/usr/bin/firefox',
    '/usr/lib/firefox/firefox',
    'C:/Program Files/Mozilla Firefox/firefox.exe',
    'C:/Program Files (x86)/Mozilla Firefox/firefox.exe',
  ],
}

// Binary names to look for on PATH, per browser.
const BROWSER_PATH_BINS = {
  chrome: ['google-chrome', 'chromium', 'chromium-browser', 'chrome'],
  firefox: ['firefox', 'firefox-esr'],
}

/** parseBrowserChoice narrows an arbitrary requested value. An unknown string
 *  resolves to chrome rather than being passed through to puppeteer, which
 *  would fail at launch with a message about an unsupported product. */
export function parseBrowserChoice(raw) {
  return raw === 'firefox' ? 'firefox' : 'chrome'
}

function resolveBrowser(kind) {
  const overrideVar = kind === 'firefox' ? 'FIREFOX_PATH' : 'CHROME_PATH'
  // An explicitly-set path that does not exist is a configuration error, not a
  // fallback trigger: silently trying the next candidate would run the checks
  // against a DIFFERENT browser than the one that was asked for.
  if (process.env[overrideVar]) {
    if (existsSync(process.env[overrideVar])) return process.env[overrideVar]
    console.error(`browser-check: ${overrideVar} is set but does not exist: ${process.env[overrideVar]}`)
    return ''
  }
  for (const p of BROWSER_CANDIDATES[kind]) {
    if (existsSync(p)) return p
  }
  // `which` catches installs outside the well-known paths.
  for (const bin of BROWSER_PATH_BINS[kind]) {
    try {
      const found = execSync('which ' + bin + ' 2>/dev/null || where ' + bin + ' 2>nul', { encoding: 'utf8' })
        .trim()
        .split('\n')[0]
      if (found && existsSync(found.trim())) return found.trim()
    } catch {
      /* not on PATH */
    }
  }
  return ''
}

const REQUIRED = process.env.BROWSER_CHECK_REQUIRE === '1'
const BROWSER = parseBrowserChoice(process.env.BROWSER_CHECK_BROWSER)
const BROWSER_EXE = resolveBrowser(BROWSER)

// How long a page is allowed to take to reach a settled state. This is a
// deadline, never a wait: rendering is observed, and the deadline only bounds
// how long we are willing to observe. It is env-overridable so the wait can be
// proven load-bearing (BROWSER_CHECK_SETTLE_MS=1 must turn the suite red).
const SETTLE_DEADLINE_MS = Number(process.env.BROWSER_CHECK_SETTLE_MS || 30_000)
// 127.0.0.1, not localhost: Firefox resolves localhost to ::1, and the dev
// server binds a single stack — Chrome falls back to IPv4 and succeeds where
// Firefox fails with "can't establish a connection" (measured 2026-10-24, the
// firefox matrix leg's first run). The mock already binds 127.0.0.1, so the
// page's origin is now the same address family as the API target.
const BASE = process.env.BASE_URL || 'http://127.0.0.1:5173'
// The mock gateway's own address: the failure modes are switched by talking to
// it directly, because the page's origin is the dev server and /__mode exists
// only on the mock.
const MOCK = process.env.MOCK_URL || 'http://127.0.0.1:4599'
const SHOTS = process.argv.includes('--shots')
const SHOT_DIR = process.env.SHOT_DIR || 'web/.browser-shots'

// ESM ignores NODE_PATH, so the global install on this machine is resolved
// explicitly: the repo's own node_modules, then the global npm root. A machine
// with neither skips these checks rather than failing the suite — unless
// BROWSER_CHECK_REQUIRE=1, which is what CI sets.
const require = createRequire(import.meta.url)
// NODE_PATH is how this machine's global npm install is reachable; an explicit
// npm root -g is tried too, because NODE_PATH is not set by default and the
// check should still find a global install when there is one.
// Backslashes are normalised away: `npm root -g` prints a Windows path with
// them, and require.resolve's {paths} option does not accept that form (it
// resolves nothing) — forward slashes work on Windows.
// require.resolve's {paths} treats each entry as a directory to resolve FROM
// (like a file's own directory), so the global install's parent is what finds
// it: "E:/dev-data/npm-global/node_modules" resolves nothing, its parent does.
const normalise = (p) => p.split(String.fromCharCode(92)).join('/')
const parentOfNodeModules = (p) => (p.endsWith('/node_modules') ? p.slice(0, -'/node_modules'.length) : p)
const candidates = []
try {
  candidates.push(parentOfNodeModules(normalise(execSync('npm root -g', { encoding: 'utf8' }).trim())))
} catch {
  /* npm not on PATH */
}
for (const p of (process.env.NODE_PATH || '').split(require('node:path').delimiter)) {
  if (p) candidates.push(normalise(p))
}
candidates.push(process.cwd())

let puppeteer
for (const root of candidates) {
  try {
    const entry = require.resolve('puppeteer-core', { paths: [root] })
    // Windows absolute paths need a file:// URL before import() will take them
    // ("Received protocol 'e:'" otherwise).
    puppeteer = await import(pathToFileURL(entry).href)
    break
  } catch {
    /* try the next root */
  }
}
if (!puppeteer) {
  const where = 'looked in ' + candidates.join(', ')
  if (REQUIRED) {
    // CI sets BROWSER_CHECK_REQUIRE=1: a green build must not be able to mean
    // "nobody ran the browser checks".
    console.error('browser-check: puppeteer-core not found (' + where + ')')
    process.exit(1)
  }
  console.log('browser-check: puppeteer-core not found (' + where + ') — skipping')
  process.exit(0)
}

if (!BROWSER_EXE) {
  const overrideVar = BROWSER === 'firefox' ? 'FIREFOX_PATH' : 'CHROME_PATH'
  const msg =
    `no ${BROWSER} found (tried ${overrideVar}, ${BROWSER_CANDIDATES[BROWSER].join(', ')}, and PATH)`
  if (REQUIRED) {
    console.error('browser-check: ' + msg)
    process.exit(1)
  }
  console.log('browser-check: ' + msg + ' — skipping')
  process.exit(0)
}

const failures = []
const notes = []
function check(name, ok, detail) {
  if (ok) {
    console.log(`  ok   ${name}`)
  } else {
    console.log(`  FAIL ${name}${detail ? ' — ' + detail : ''}`)
    failures.push(name)
  }
}

async function newPage(browser, viewport = { width: 1600, height: 1000 }) {
  const page = await browser.newPage()
  await page.setViewport(viewport)
  await page.evaluateOnNewDocument(() => localStorage.setItem('levee.token', 'browser-check'))
  await instrument(page)
  const errors = []
  page.on('pageerror', (e) => errors.push(String(e).slice(0, 200)))
  page.on('console', (m) => {
    if (m.type() === 'error' && !m.text().includes('Failed to load resource')) errors.push(m.text().slice(0, 200))
  })
  page._errors = errors
  return page
}

// instrument counts the page's own REST calls so a wait can be judged on
// "the data has arrived" instead of "some milliseconds passed". It runs before
// any page script (evaluateOnNewDocument), so the requests fired during mount
// are counted — a counter installed afterwards observes nothing.
//
// Only /api traffic is counted. The monitor page holds an EventSource open for
// its SSE stream, and a wait that includes it never settles — which is the same
// reason open() below navigates on domcontentloaded and not networkidle2.
// axios uses XMLHttpRequest and the mock-mode switch uses fetch, so both
// transports are wrapped.
function instrument(page) {
  return page.evaluateOnNewDocument(() => {
    window.__leveeReq = { inflight: 0, last: Date.now() }
    // A finished request is not a painted page: axios resolves on a microtask
    // and Vue re-renders on the next frame, so the request counter alone still
    // lets an assertion read the pre-paint DOM. Tracking the last DOM mutation
    // makes the settle signal "nothing is changing" — which says nothing about
    // whether what it settled on is CORRECT, so it cannot soften any assertion.
    window.__leveeDom = { last: Date.now() }
    new MutationObserver(() => {
      window.__leveeDom.last = Date.now()
    }).observe(document, { subtree: true, childList: true, characterData: true, attributes: true })
    const counted = (u) => String(u).includes('/api') && !isStream(String(u))
    // The two SSE routes are NOT counted: a stream never finishes, so
    // counting it would make every wait unbounded — the same reason the
    // EventSource client was invisible to this counter. The stream client is
    // fetch-based now, so the counter WOULD see it; excluding it keeps the
    // settle signal meaning "the page's data arrived".
    const isStream = (u) => u.includes('/alerts/stream') || /\/events(\?|$)/.test(u)
    const start = () => {
      window.__leveeReq.inflight++
      window.__leveeReq.last = Date.now()
    }
    const end = () => {
      window.__leveeReq.inflight = Math.max(0, window.__leveeReq.inflight - 1)
      window.__leveeReq.last = Date.now()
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
      return nativeFetch.apply(this, arguments).finally(end)
    }
  })
}

// settled reports whether the view has mounted AND has no REST call outstanding.
// It deliberately says nothing about WHAT rendered: the assertions below stay
// the judges of correctness while this only removes the race.
function settled(page) {
  return page.evaluate(() => {
    const title = document.querySelector('.levee-page h1, .levee-page h2, .not-found__title')
    const mounted = !!((title && title.textContent) || '').trim()
    const r = window.__leveeReq
    const d = window.__leveeDom
    if (!mounted || !r || !d) return false
    // Both signals must have been quiet: the LATER of the two timestamps is
    // when activity last happened.
    const lastActivity = Math.max(r.last, d.last)
    return r.inflight === 0 && Date.now() - lastActivity > 150
  })
}

// settleDiagnosis explains, in the page's own terms, why settled() said no.
//
// Why this exists: this suite has a documented history of going red on
// windows-latest on a DIFFERENT assertion each time while the ubuntu leg of the
// same commit passed (CHANGELOG: 「浏览器检查假红的根因坐实」). That fix removed
// the sleep from the synchronisation path but left the timeout opaque — a bare
// "settle timeout" says nothing about WHICH of settled()'s three inputs failed,
// and the assertion that follows reports only its own reading, so the DOM that
// produced the timeout is gone by the time anyone reads the log. Two
// investigations have already paid for that opacity. The three inputs map to
// three different causes:
//   mounted=false   the view never rendered (route chunk failed to load, or the
//                   app never booted) — an application fault, not a timing one.
//   inflight>0      a REST call is still outstanding — a hung or retried request.
//   quiet<=150ms    the DOM is still changing — an animation or a poll loop.
// Reporting all three turns "it flaked again" into a fact about the page.
async function settleDiagnosis(page) {
  let d
  try {
    d = await page.evaluate(() => {
      const titleEl = document.querySelector('.levee-page h1, .levee-page h2, .not-found__title')
      const title = ((titleEl && titleEl.textContent) || '').trim()
      const r = window.__leveeReq
      const dom = window.__leveeDom
      const now = Date.now()
      return {
        title,
        selector: titleEl ? titleEl.tagName.toLowerCase() : null,
        inflight: r ? r.inflight : null,
        sinceReq: r && r.last ? now - r.last : -1,
        sinceDom: dom && dom.last ? now - dom.last : -1,
        states: [...document.querySelectorAll('.state__title')].map((e) => (e.textContent || '').trim()),
        rows: document.querySelectorAll('.el-table__row').length,
        url: location.pathname + location.search,
        // The screenshot is the best record of a view that never mounted, but
        // artifacts can be missing (hidden-dir upload filters, cancelled
        // runs). A short text excerpt travels in the log itself, so "blank
        // page" and "back at the login form" are distinguishable without one.
        readyState: document.readyState,
        body: (() => {
          const el = document.querySelector('#app') || document.body
          return (((el && el.innerText) || '') + '').replace(/\s+/g, ' ').trim().slice(0, 200)
        })(),
      }
    })
  } catch (err) {
    // Reading the page can fail for its own reason (mid-navigation context
    // destruction). Say that rather than reporting a confident wrong cause.
    return { summary: 'could not read the page at all: ' + String(err).slice(0, 120), errors: [] }
  }
  const cause = !d.title
    ? 'no route title was ever rendered (the view did not mount)'
    : d.inflight
      ? `a REST call never finished (inflight=${d.inflight}, last activity ${d.sinceReq}ms ago)`
      : `the DOM was still changing (last mutation ${d.sinceDom}ms ago, needs >150ms of quiet)`
  const summary = [
    cause,
    `url=${d.url}`,
    `h1=${JSON.stringify(d.title)}${d.selector ? ' (<' + d.selector + '>)' : ''}`,
    `state titles=${JSON.stringify(d.states)}`,
    `rows=${d.rows}`,
    `readyState=${d.readyState}`,
    `body=${JSON.stringify(d.body)}`,
  ].join('; ')
  return { summary, errors: page._errors || [] }
}

async function waitForSettled(page, label) {
  const deadline = Date.now() + SETTLE_DEADLINE_MS
  while (Date.now() < deadline) {
    let done = false
    try {
      done = await settled(page)
    } catch {
      // Navigating mid-poll destroys the execution context; keep polling, the
      // deadline is the backstop and the assertion below is the real verdict.
      done = false
    }
    if (done) return true
    await sleep(60)
  }
  const diagnosis = await settleDiagnosis(page)
  notes.push(`settle timeout at ${label} — ${diagnosis.summary}`)
  console.log(`  NOTE settle timeout after ${SETTLE_DEADLINE_MS}ms at ${label} — asserting on what is on screen`)
  console.log(`       why: ${diagnosis.summary}`)
  if (diagnosis.errors.length) console.log(`       page errors: ${JSON.stringify(diagnosis.errors)}`)
  // A screenshot of the state that produced the timeout. Only taken here (and
  // only with --shots) because the failing region is not necessarily one of the
  // routes test [1] screenshots — the empty tier of test [2] is exactly that,
  // which is why the previous two investigations had to reason from assertion
  // text alone.
  if (SHOTS) {
    const shot = `${SHOT_DIR}/settle-timeout${label.replace(/\W+/g, '_')}.png`
    try {
      await page.screenshot({ path: shot })
      console.log(`       screenshot: ${shot}`)
    } catch (err) {
      console.log(`       screenshot failed: ${String(err).slice(0, 120)}`)
    }
  }
  return false
}

// No per-call settle budget: the deadline is a single global knob
// (SETTLE_DEADLINE_MS). The sleep era used to pass a per-call millisecond
// count here, and three call sites still carried the argument long after the
// wait stopped reading it — a number that looked like configuration and had no
// effect. If a page ever genuinely needs longer, that is an argument about the
// deadline for everyone, not a quiet per-site override.
async function open(page, path) {
  // domcontentloaded, never networkidle2: the monitor's SSE stream keeps a
  // connection open, so "idle" never arrives and a networkidle wait just burns
  // the timeout.
  await page.goto(BASE + path, { waitUntil: 'domcontentloaded', timeout: 30_000 })
  // The former `await sleep(settleMs)` here was the suite's only synchronisation
  // between "navigation started" and "assertions read the DOM", and it was
  // wrong: the view's chunk is compiled on demand by Vite and its data arrives
  // asynchronously, so on a contended runner the read happened before the
  // paint. That is not hypothetical — three unrelated dependency bumps each went
  // red on a DIFFERENT assertion (`rows=0`, `title=""`, an unchanged url) with
  // the page reporting no error, on windows only, while the ubuntu leg of the
  // same commit passed. Deleting the sleeps reproduces those exact signatures
  // locally. Waiting for the page's own outstanding-request count removes the
  // clock as a judge without weakening what is asserted.
  return waitForSettled(page, path)
}

// warmUp loads the shell once and waits until the FIRST VIEW HAS ACTUALLY
// RENDERED, then throws the page away. The compile cost of the first view
// lands here rather than inside the first assertion.
//
// It waits for content rather than sleeping a fixed time: on a slow runner
// (the windows CI box) Vite compiled /changes' chunk well beyond 3.5s, so the
// FIRST route of the run then failed with an empty h1 while every later route
// passed — the artefact looked like "two routes are broken" but it was one
// cold transform. Waiting for the h1 makes the warm-up cost the same
// everywhere.
async function warmUp(browser) {
  const page = await browser.newPage()
  await page.goto(BASE + '/changes', { waitUntil: 'domcontentloaded', timeout: 30_000 })
  const deadline = Date.now() + Math.max(SETTLE_DEADLINE_MS, 60_000)
  while (Date.now() < deadline) {
    const h1 = await page.evaluate(() => document.querySelector('.levee-page h1')?.textContent?.trim() || '')
    const rows = await page.evaluate(() => document.querySelectorAll('.el-table__row').length)
    if (h1 && rows > 0) break
    await sleep(500)
  }
  await page.close()
}

const text = (page, sel) => page.evaluate((s) => (document.querySelector(s)?.textContent || '').trim(), sel)

// How long Chrome gets to start. Deliberately a SEPARATE budget from
// SETTLE_DEADLINE_MS, and the difference is the whole argument for one being
// raisable and the other not:
//
//   - SETTLE_DEADLINE_MS gates when we stop observing the page and assert on
//     what is there, so raising it would weaken what the assertions mean. It is
//     a judgement proxy and stays where it is.
//   - This one waits for an external process to print its websocket endpoint.
//     No assertion depends on how long that takes, so a longer budget cannot
//     turn a wrong verdict into a right one.
//
// puppeteer's default is 30s. A windows CI runner has exceeded it: run
// 39949099138's sibling job died with "Timed out after 30000 ms while waiting
// for the WS endpoint URL to appear in stdout" — Chrome never started, 38s
// after "launching Chrome" and with no screenshot and no settle note, which is
// a DIFFERENT failure from the settle-timeout flake this suite's notes describe.
// Local measurement: 0.4–1.2s idle. 90s is a cold-filesystem allowance, not a
// contended-machine estimate.
const CHROME_LAUNCH_TIMEOUT_MS = Number(process.env.BROWSER_CHECK_LAUNCH_MS || 90_000)

console.log(`browser-check: launching ${BROWSER} (${BROWSER_EXE})`)
// Per-engine args. The two engines accept disjoint flag sets: FirefoxLauncher
// computes its own --headless and APPENDS user args verbatim (verified in
// puppeteer-core's FirefoxLauncher.js), so Chrome-only flags would reach a
// binary that rejects unknown options — the probe that proved firefox works
// passed NO custom args, which is exactly why.
const LAUNCH_ARGS = BROWSER === 'firefox'
  ? [] // Firefox headless comes from the launcher itself; nothing to add.
  : ['--no-sandbox', '--headless=new', '--disable-dev-shm-usage', '--hide-scrollbars', '--force-color-profile=srgb']
// Chrome's own stdout/stderr are evidence for the launch-failure mode.
//
// The台账 records what that mode looks like: Chrome never printed its WS
// endpoint, there was no screenshot and no settle note, and the job ended 38s
// later. What it could NOT record is WHY — because the browser process's
// output went nowhere. With dumpio on, the browser's chatter (a profile
// directory in use, a missing DLL, a sandbox complaint) lands in the job log
// next to the launch error, and the next occurrence is diagnosable instead of
// merely dated.
//
// It is opt-in (BROWSER_CHECK_DUMPIO=1) because in the normal path it adds
// noise nobody reads; the repro probe turns it on.
const DUMPIO = process.env.BROWSER_CHECK_DUMPIO === '1'

let browser
try {
  browser = await puppeteer.default.launch({
    // `browser` is what makes this firefox; on chrome it is a no-op. Passing it
    // unconditionally keeps one launch site rather than two that can drift.
    browser: BROWSER,
    executablePath: BROWSER_EXE,
    timeout: CHROME_LAUNCH_TIMEOUT_MS,
    args: LAUNCH_ARGS,
    ...(DUMPIO ? { dumpio: true } : {}),
  })
} catch (err) {
  // Name which failure this is. The launcher's own message is one line that
  // reads like an assertion failure, and the two have completely different
  // responses: one means the console regressed, the other means the runner was
  // slow to start a browser process.
  console.error(
    `browser-check: Chrome did not start within ${CHROME_LAUNCH_TIMEOUT_MS}ms. ` +
      `This is a runner/browser-startup failure, NOT a console assertion: ${err && err.message ? err.message : err}`,
  )
  process.exit(1)
}

if (SHOTS && !existsSync(SHOT_DIR)) mkdirSync(SHOT_DIR, { recursive: true })

// ---------------------------------------------------------------------------
await warmUp(browser)

console.log('\n[1] every route renders its shell and its data')
const routes = [
  ['/changes', '变更看板', '.el-table__row'],
  ['/approval', '审批中心', '.el-table__row'],
  ['/monitor/run-1000', '执行监控', '.batch'],
  ['/audit', '审计查询', null],
  ['/cluster', '集群状态', null],   // node cards depend on the backend: see [7]
  ['/targets', '目标机管理', null],
  ['/templates', '模板管理', null],
  ['/system', '系统状态', null],
  ['/changes/run-1000', '变更详情', '.detail'],
  ['/not-a-page', '未找到', null],
]
for (const [path, title, rowSel] of routes) {
  const page = await newPage(browser)
  await open(page, path)
  const h1 = await text(page, '.levee-page h1, .levee-page h2, .not-found__title')
  const rows = rowSel ? await page.evaluate((s) => document.querySelectorAll(s).length, rowSel) : -1
  check(`${path} renders`, h1.length > 0 && page._errors.length === 0, `h1="${h1}" errors=${JSON.stringify(page._errors)}`)
  if (rowSel) check(`${path} has data rows`, rows > 0, `rows=${rows}`)
  if (SHOTS) await page.screenshot({ path: `${SHOT_DIR}/${path.replace(/\W+/g, '_')}.png` })
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1b] the alert stream feeds the header badge — SSE, not a request')
{
  const page = await newPage(browser)
  await open(page, '/changes')
  // The badge is fed by the SSE connection the shell opens at mount, and the
  // request counter cannot observe EventSource — so the wait is on the badge
  // itself. A stream that 404s (or connects and delivers nothing) leaves
  // el-badge hidden and this fails — on BOTH engines, not just on Firefox,
  // which is the only way Chrome's legs can catch the mock losing this
  // endpoint again: Chrome swallows an EventSource failure silently, and the
  // renders checks above would stay green on a broken stream.
  const badgeText = async () =>
    page.evaluate(() => {
      const sup = document.querySelector('.el-badge__content')
      if (!sup) return ''
      return window.getComputedStyle(sup).display === 'none' ? '' : sup.textContent.trim()
    })
  const deadline = Date.now() + SETTLE_DEADLINE_MS
  let badge = await badgeText()
  while (!badge && Date.now() < deadline) {
    await sleep(300)
    badge = await badgeText()
  }
  check("the badge shows the stream's critical count", badge === '1', `badge="${badge}"`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1c] the chain panel says WHICH chain, and WHICH digest')
{
  const page = await newPage(browser)
  await open(page, '/changes/run-1000')
  // The evidence panel is found BY ITS HEADING, not by ".lv-panel": the detail
  // page has several panels and querySelector would have handed us the first
  // one (the change's own fields), which says nothing about the chain.
  const panel = await page.evaluate(() => {
    const el = [...document.querySelectorAll('.lv-panel')].find((p) =>
      (p.querySelector('h3')?.textContent || '').includes('生命周期与证据链'),
    )
    return (el?.textContent || '').trim()
  })
  // The verdict comes off the message PREFIX the server guarantees
  // (docs/levee-api.md §13.2c). The mock sends "hash chain valid: …", so the
  // console must read "哈希链完整" — a page that fell back to its own wording
  // would still pass the unit tests, and only this check would notice.
  check('the chain verdict reads the server prefix', panel.includes('哈希链完整'), `panel="${panel.slice(0, 200)}"`)
  // …and the digest mode has to be NAMED: the same label means a weaker
  // guarantee on an unkeyed deployment (anyone who can write to the store can
  // recompute the whole chain). The mock answers unkeyed on purpose.
  check('the digest mode is named', panel.includes('无口令摘要'), `panel="${panel.slice(0, 200)}"`)
  check('the algorithm is named', panel.includes('SHA-256'), `panel="${panel.slice(0, 200)}"`)
  // …and the weaker guarantee has to be stated, not just implied by a tag.
  check('the unkeyed caveat reaches the reader', panel.includes('未配置审计口令'), `panel="${panel.slice(0, 200)}"`)
  const storedPlan = await page.evaluate(() => {
    const el = [...document.querySelectorAll('.lv-panel')].find((p) =>
      (p.querySelector('h3')?.textContent || '').includes('执行计划'),
    )
    return (el?.textContent || '').replace(/\s+/g, ' ').trim()
  })
  // includePlan=true must attach the STORED artifact, not merely make the plan
  // panel appear: its impact summary and a target from the second batch are
  // both read straight off the wire.
  check('the stored plan reaches the detail page',
    storedPlan.includes('2 个数据库目标') && storedPlan.includes('10.0.1.12'),
    `plan="${storedPlan.slice(0, 220)}"`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1d] the system page renders the wire values, not blank cells')
{
  const page = await newPage(browser)
  await open(page, '/system')
  // The kv pairs render only after /system/status and /system/version answer,
  // so poll for the store backend the way [1b] polls for the badge — asserting
  // on the pre-fetch DOM would read empty cells and call it a failure (or, on a
  // fast day, a false pass).
  const readKv = () => page.evaluate(() => {
    const out = {}
    for (const k of document.querySelectorAll('.lv-kv__k')) {
      const v = k.nextElementSibling
      if (v && v.classList.contains('lv-kv__v')) out[k.textContent.trim()] = v.textContent.trim()
    }
    return out
  })
  const deadline = Date.now() + SETTLE_DEADLINE_MS
  let kv = await readKv()
  while (!(kv['存储后端'] && kv['提交']) && Date.now() < deadline) {
    await sleep(300)
    kv = await readKv()
  }
  // These are the cells the 2026-11-17 audit found blank in production while
  // the mock looked fine: the store backend (B-04's wire shape), the uptime
  // (an int64 the wire sends as a STRING), and the git commit / toolchain
  // (the mock invented commit/builtAt where the wire sends gitCommit/goVersion).
  check('存储后端 names the store', kv['存储后端'] === 'sqlite', `存储后端="${kv['存储后端']}"`)
  check('运行时长 is rendered, not blank', (kv['运行时长'] || '').length > 0 && kv['运行时长'] !== '未知', `运行时长="${kv['运行时长']}"`)
  check('提交 shows the git commit', (kv['提交'] || '').length > 0, `提交="${kv['提交']}"`)
  check('工具链 shows the go version', (kv['工具链'] || '').length > 0, `工具链="${kv['工具链']}"`)
  check('known empty active runs renders zero', kv['活跃执行'] === '0', `活跃执行="${kv['活跃执行']}"`)
  check('known empty paused runs renders zero', kv['暂停执行'] === '0', `暂停执行="${kv['暂停执行']}"`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1e] the DB change ticket renders all seven sections with their content')
{
  const page = await newPage(browser)
  await open(page, '/changes/run-1003/ticket')
  const headDeadline = Date.now() + SETTLE_DEADLINE_MS
  let head = await text(page, '.ticket-head__label')
  while (!head && Date.now() < headDeadline) {
    await sleep(300)
    head = await text(page, '.ticket-head__label')
  }
  check('the ticket is the completed run, not an empty sheet', head === '数据库主从切换演练', `head="${head}"`)
  const tabs = await page.evaluate(() =>
    [...document.querySelectorAll('.ticket-view .el-tabs__item')].map((el) => el.textContent.trim()))
  const expected = [
    ['变更信息', 'db-failover-drill.yaml'],
    ['SQL 与审核', 'settlement_channel'],
    ['回滚方案', 'evidence/run-1003/schema/accounts.sql'],
    ['变更窗口', '02:00–03:00'],
    ['审批链', '快照与回退证据齐全'],
    ['执行证据', '2 个批次、4 个目标全部完成并留证'],
    ['审计验证', '校验通过'],
  ]
  check('all seven sections are present in order',
    JSON.stringify(tabs) === JSON.stringify(expected.map(([label]) => label)), JSON.stringify(tabs))
  // Counting labels alone would pass with seven blank panes. Activate each one
  // and read only the VISIBLE pane, so a missing route, an unwrapped response,
  // or a section-shaped-but-empty fixture all fail here.
  for (const [label, token] of expected) {
    const clicked = await page.evaluate((name) => {
      const tab = [...document.querySelectorAll('.ticket-view .el-tabs__item')]
        .find((el) => el.textContent.trim() === name)
      if (!(tab instanceof HTMLElement)) return false
      tab.click()
      return true
    }, label)
    let active = ''
    const tabDeadline = Date.now() + SETTLE_DEADLINE_MS
    while (active !== label && Date.now() < tabDeadline) {
      await sleep(100)
      active = await text(page, '.ticket-view .el-tabs__item.is-active')
    }
    const pane = await page.evaluate(() => {
      const visible = [...document.querySelectorAll('.ticket-view .el-tab-pane')]
        .find((el) => window.getComputedStyle(el).display !== 'none')
      return (visible?.textContent || '').replace(/\s+/g, ' ').trim()
    })
    check(`${label} activates and renders its own evidence`, clicked && active === label && pane.includes(token),
      `clicked=${clicked} active="${active}" token="${token}" pane="${pane.slice(0, 180)}"`)
  }
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1f] the alert table spends its measured column budget at 1024 and 1280')
{
  const page = await newPage(browser, { width: 1024, height: 900 })
  await open(page, '/alerts')
  const readLayout = () => page.evaluate(() => {
    const labels = [...document.querySelectorAll('.el-table__header-wrapper th')].map((el) => el.textContent.trim())
    const table = document.querySelector('.el-table')
    const last = document.querySelector('.el-table__header-wrapper th:last-child')
    return {
      rows: document.querySelectorAll('.el-table__row').length,
      labels,
      tableRight: table ? Math.round(table.getBoundingClientRect().right) : 0,
      lastRight: last ? Math.round(last.getBoundingClientRect().right) : 0,
    }
  })
  const deadline = Date.now() + SETTLE_DEADLINE_MS
  let layout = await readLayout()
  while (layout.rows === 0 && Date.now() < deadline) {
    await sleep(300)
    layout = await readLayout()
  }
  // Pre-fix measurement: table right=975, environment right=1031 and firing
  // time right=1161, with no horizontal scroll. The two secondary columns must
  // yield; the firing time is not optional evidence.
  check('1024 hides source/environment and keeps firing time',
    layout.rows > 0 && !layout.labels.includes('来源') && !layout.labels.includes('环境') && layout.labels.includes('触发时间'),
    JSON.stringify(layout))
  check('1024 keeps the last column inside the table', layout.lastRight > 0 && layout.lastRight <= layout.tableRight + 1,
    `lastRight=${layout.lastRight} tableRight=${layout.tableRight}`)

  await page.setViewport({ width: 1280, height: 900 })
  await open(page, '/alerts')
  layout = await readLayout()
  check('1280 restores every column', ['级别', '标题', '目标', '来源', '环境', '触发时间'].every((x) => layout.labels.includes(x)),
    JSON.stringify(layout.labels))
  check('1280 also keeps the last column inside the table', layout.lastRight > 0 && layout.lastRight <= layout.tableRight + 1,
    `lastRight=${layout.lastRight} tableRight=${layout.tableRight}`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1g] every create-template entry point uses the same words')
{
  const page = await newPage(browser)
  await open(page, '/templates')
  const labels = await page.evaluate(() =>
    [...document.querySelectorAll('button')].map((el) => el.textContent.trim()).filter((t) => t.includes('模板')))
  check('the header and empty state agree on 创建模板',
    labels.filter((t) => t === '创建模板').length >= 2 && !labels.includes('新建模板'), JSON.stringify(labels))
  const clicked = await page.evaluate(() => {
    const button = [...document.querySelectorAll('button')].find((el) => el.textContent.trim() === '创建模板')
    if (!(button instanceof HTMLElement)) return false
    button.click()
    return true
  })
  const titleDeadline = Date.now() + SETTLE_DEADLINE_MS
  let title = ''
  while (!title && Date.now() < titleDeadline) {
    await sleep(100)
    title = await text(page, '.el-dialog__title')
  }
  check('the dialog uses the same create wording', clicked && title === '创建模板', `clicked=${clicked} title="${title}"`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1h] narrow approval keeps the actor readable, desktop keeps the keyboard hint')
{
  const page = await newPage(browser, { width: 768, height: 900 })
  await open(page, '/approval')
  const readApprovalHead = () => page.evaluate(() => {
    const label = document.querySelector('.approver__label')
    const hint = document.querySelector('.kbd-hint')
    const r = label?.getBoundingClientRect()
    return {
      labelWidth: r ? Math.round(r.width) : 0,
      labelHeight: r ? Math.round(r.height) : 0,
      hintVisible: hint ? window.getComputedStyle(hint).display !== 'none' : false,
      hintText: hint?.textContent?.trim() || '',
    }
  })
  let head = await readApprovalHead()
  // Pre-fix measurement at 768: the long keyboard hint squeezed 审批人 into a
  // 12px × 56px vertical strip. The hint yields below 1400, and the label's
  // flex/white-space rules now keep it on one line. Width is font-dependent:
  // Linux renders the same label at 27×19, so the bound rejects the old 12px
  // strip without hard-coding one platform's wider glyphs.
  check('768 keeps 审批人 on one line', head.labelWidth >= 24 && head.labelHeight <= 24, JSON.stringify(head))
  check('768 drops the space-hungry keyboard hint', !head.hintVisible, JSON.stringify(head))

  await page.setViewport({ width: 1600, height: 900 })
  await open(page, '/approval')
  head = await readApprovalHead()
  check('1600 restores the keyboard hint', head.hintVisible && head.hintText.includes('移动'), JSON.stringify(head))
  check('1600 also keeps 审批人 on one line', head.labelWidth >= 24 && head.labelHeight <= 24, JSON.stringify(head))
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[1i] narrow core pages keep columns, titles and scroll affordances readable')
await runNarrowGeometryChecks({ browser, newPage, open, check, sleep, SETTLE_DEADLINE_MS })

// ---------------------------------------------------------------------------
console.log('\n[2] the three tiers: empty / failed / forbidden are distinct')
{
  const page = await newPage(browser)
  // ok
  await open(page, '/changes')
  const okRows = await page.evaluate(() => document.querySelectorAll('.el-table__row').length)
  check('normal mode shows rows', okRows > 0, `rows=${okRows}`)

  // forbidden: the region answers in place, and the table is not silently empty
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=forbidden')
  await open(page, '/changes')
  const forbiddenText = await text(page, '.state__title')
  check('403 renders the forbidden tier (not "no data")', forbiddenText.includes('没有权限'), `title="${forbiddenText}"`)

  // empty: a genuinely empty list is its own answer
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=empty')
  await open(page, '/changes')
  const emptyText = await text(page, '.state__title')
  const emptyHint = await text(page, '.state__hint')
  check('empty list renders the empty tier', emptyText.includes('没有数据'), `title="${emptyText}"`)
  check('the empty tier offers a next step', emptyHint.length > 0, `hint="${emptyHint}"`)

  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=ok')
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[3] the trend chart draws what the endpoint said')
{
  const page = await newPage(browser)
  await open(page, '/changes')
  const segs = await page.evaluate(() => document.querySelectorAll('.trend__seg').length)
  check('the chart draws stacked segments', segs > 20, `segments=${segs}`)
  const legend = await page.evaluate(() =>
    [...document.querySelectorAll('.trend__legend-item')].map((e) => e.textContent.trim()),
  )
  check('the legend is the five series in order',
    JSON.stringify(legend) === JSON.stringify(['成功', '进行中', '已回滚', '失败', '已中止']),
    JSON.stringify(legend))
  // Each segment must have a non-zero height: a bar with height 0 is a series
  // the CSS could not colour.
  const zero = await page.evaluate(() =>
    [...document.querySelectorAll('.trend__seg')].filter((r) => Number(r.getAttribute('height')) < 0.5).length)
  check('every segment has height', zero === 0, `zero-height=${zero}`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[4] the target map is windowed and its scrollbar is honest')
{
  const page = await newPage(browser)
  await open(page, '/monitor/run-fleet')
  const m = await page.evaluate(() => {
    const box = document.querySelector('.map-scroll')
    const rows = [...document.querySelectorAll('.map tbody tr')].filter((r) => !r.classList.contains('map__spacer'))
    const padTop = document.querySelectorAll('.map__spacer')[0].getBoundingClientRect().height
    const first = rows[0].querySelector('td').textContent
    const pitch = rows.length > 1
      ? Math.round(rows[1].getBoundingClientRect().top - rows[0].getBoundingClientRect().top)
      : 0
    return { rows: rows.length, scrollH: Math.round(box.scrollHeight), padTop: Math.round(padTop), first, pitch }
  })
  check('the map renders a window, not the fleet', m.rows > 0 && m.rows < 100, `rows=${m.rows}`)
  check('the scrollbar describes every host (300 x 27 + header)', Math.abs(m.scrollH - 8152) < 40, `scrollHeight=${m.scrollH}`)
  check('the row pitch is the measured 27px', m.pitch === 27, `pitch=${m.pitch}`)

  // Scroll to the bottom: the last host in the window must be the last row of
  // the sort, and the padding must have grown to match.
  const bottom = await page.evaluate(async (deadlineMs) => {
    const read = () => {
      const rows = [...document.querySelectorAll('.map tbody tr')].filter((r) => !r.classList.contains('map__spacer'))
      const spacers = document.querySelectorAll('.map__spacer')
      return {
        rows: rows.length,
        padTop: spacers.length ? Math.round(spacers[0].getBoundingClientRect().height) : -1,
        padBottom: spacers.length > 1 ? Math.round(spacers[1].getBoundingClientRect().height) : -1,
        first: rows.length ? rows[0].querySelector('td').textContent : '',
        last: rows.length ? rows[rows.length - 1].querySelector('td').textContent : '',
      }
    }
    const box = document.querySelector('.map-scroll')
    const before = read().first
    box.scrollTop = box.scrollHeight
    // The re-windowing is a Vue reactive tick, so wait until the first visible
    // host actually CHANGES — a settle signal that is not the value being
    // asserted below — instead of trusting a fixed 300ms.
    const until = Date.now() + deadlineMs
    let cur = read()
    while (Date.now() < until) {
      cur = read()
      if (cur.first !== before) break
      await new Promise((r) => setTimeout(r, 40))
    }
    return cur
  }, SETTLE_DEADLINE_MS)
  check('scrolling to the bottom lands on the last rows', bottom.padBottom === 0, `padBottom=${bottom.padBottom}`)
  check('the window shrank to what is left', bottom.rows > 0 && bottom.rows < 100, `rows=${bottom.rows}`)
  if (SHOTS) await page.screenshot({ path: `${SHOT_DIR}/monitor_fleet.png` })
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[4c] both densities agree with the pitches the windowing math uses')
{
  // Why this is a browser check and not a unit test: MAP_ROW_PITCH{,_COMPACT}
  // are MEASURED constants, so the unit tests can only compare them with
  // themselves. Nothing there can tell whether the stylesheet still produces
  // those pitches — which is exactly the drift that made the map's scrollbar
  // lie the first time (the CSS box model said 21, reality said 27). Measuring
  // the real DOM at BOTH densities is what keeps the two in step.
  const measured = {}
  for (const [density, expectedPitch, expectedCellPad] of [
    ['comfortable', 27, '4px'],
    ['compact', 23, '2px'],
  ]) {
    const page = await newPage(browser)
    // The inline bootstrap in index.html reads this before first paint, so
    // setting it through evaluateOnNewDocument exercises the real path rather
    // than adding the class by hand.
    await page.evaluateOnNewDocument((d) => localStorage.setItem('levee-density', d), density)
    await open(page, '/monitor/run-fleet')
    const m = await page.evaluate(() => {
      const box = document.querySelector('.map-scroll')
      const rows = [...document.querySelectorAll('.map tbody tr')].filter((r) => !r.classList.contains('map__spacer'))
      const padY = getComputedStyle(document.querySelector('.map__cell')).paddingTop
      const pitch = rows.length > 1
        ? Math.round(rows[1].getBoundingClientRect().top - rows[0].getBoundingClientRect().top)
        : 0
      return { pitch, padY, scrollH: Math.round(box.scrollHeight), compact: document.documentElement.classList.contains('density-compact') }
    })
    check(`${density}: the class is ${density === 'compact' ? 'applied' : 'absent'}`,
      m.compact === (density === 'compact'), `compact-class=${m.compact}`)
    check(`${density}: the map cell padding is ${expectedCellPad}`, m.padY === expectedCellPad, `padding-top=${m.padY}`)
    check(`${density}: the row pitch is the measured ${expectedPitch}px`, m.pitch === expectedPitch, `pitch=${m.pitch}`)
    // 300 hosts in the fixture, plus the header row whose own padding follows
    // the same knob (which is why this is a tolerance, not an equality: the
    // header contributes 47px comfortable and 44px compact).
    check(`${density}: the scrollbar still describes every host`,
      Math.abs(m.scrollH - (300 * expectedPitch + 45)) < 6, `scrollHeight=${m.scrollH}`)
    measured[density] = m.pitch
    await page.close()
  }
  check('compact is denser, not merely spelled differently',
    measured.compact < measured.comfortable, `${measured.compact} < ${measured.comfortable}`)

  // Leave the shared browser context back at the default: localStorage is per
  // profile, not per page, so every block after this one would otherwise run
  // compact.
  const reset = await newPage(browser)
  await reset.evaluateOnNewDocument(() => localStorage.setItem('levee-density', 'comfortable'))
  await open(reset, '/changes')
  const restored = await reset.evaluate(() => document.documentElement.classList.contains('density-compact'))
  check('the density block leaves the default behind for the rest of the run', restored === false, `still-compact=${restored}`)
  await reset.close()
}

// ---------------------------------------------------------------------------
console.log('\n[4b] the cluster page renders takeover settlements')
{
  const page = await newPage(browser)
  // The mock reports one still-interrupted run and one since resumed, so the
  // timeline must show BOTH statuses — a timeline that stamped the settlement
  // moment instead of the run's current status would report both as
  // interrupted, which is the bug internal/grpc/rest_takeover.go exists to
  // avoid.
  await open(page, '/cluster')
  const rows = await page.evaluate(() =>
    [...document.querySelectorAll('.takeover')].map((li) => ({
      run: li.querySelector('.takeover__run')?.textContent?.trim() || '',
      status: li.querySelector('.status__label')?.textContent?.trim() || '',
    })),
  )
  check('the takeover timeline renders both events', rows.length === 2, `rows=${JSON.stringify(rows)}`)
  const byRun = Object.fromEntries(rows.map((r) => [r.run, r.status]))
  check('a still-interrupted run reads as interrupted', byRun['run-1003'] === '已中断', JSON.stringify(byRun))
  check('a resumed run reads as its current status', byRun['run-1002'] === '执行中', JSON.stringify(byRun))
  if (SHOTS) await page.screenshot({ path: `${SHOT_DIR}/cluster_takeovers.png` })
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[4d] the gate panel: one ad-hoc check, three outcomes kept apart')
{
  const page = await newPage(browser)
  await open(page, '/monitor/run-1000')
  await waitForSettled(page, 'gate panel')

  // The trigger is the panel head's 单步验证… button and el-dialog teleports
  // to <body> (append-to-body), so every dialog selector below addresses the
  // document, not the panel. [@ELEMENT_PLUS: el-input spreads $attrs onto the
  // native input (inheritAttrs:false), so the 命令 field is found by its
  // placeholder, which lands on the <input> itself.]
  const openDialog = async () => {
    await page.evaluate(() => {
      const btn = [...document.querySelectorAll('button')]
        .find((b) => (b.textContent || '').trim() === '单步验证…')
      if (!btn) throw new Error('the 单步验证… trigger is not on the page')
      btn.click()
    })
    await page.waitForFunction(
      () => {
        const t = document.querySelector('.el-dialog__title')
        return !!t && t.textContent.trim() === '单步验证'
      },
      { timeout: SETTLE_DEADLINE_MS, polling: 60 },
    ).catch(() => null)
  }
  const closeDialog = async () => {
    await page.evaluate(() => {
      const btn = [...document.querySelectorAll('.el-dialog__footer button')]
        .find((b) => (b.textContent || '').trim() === '关闭')
      if (btn) btn.click()
    })
    // el-dialog hides its overlay rather than unmounting it (destroyOnClose is
    // off), so "gone" means the overlay is display:none, not "no .el-dialog".
    await page.waitForFunction(
      () => {
        const o = document.querySelector('.el-overlay')
        return !o || getComputedStyle(o).display === 'none'
      },
      { timeout: SETTLE_DEADLINE_MS, polling: 60 },
    ).catch(() => null)
  }
  const fillCmd = async (text) => {
    await page.waitForFunction(
      () => !!document.querySelector('input[placeholder="systemctl is-active nginx"]'),
      { timeout: SETTLE_DEADLINE_MS, polling: 60 },
    ).catch(() => null)
    await page.evaluate((t) => {
      const inp = document.querySelector('input[placeholder="systemctl is-active nginx"]')
      if (!inp) throw new Error('the 命令 field did not render (is the dialog on cmd?)')
      inp.value = t
      inp.dispatchEvent(new Event('input', { bubbles: true }))
    }, text)
  }
  const runCheck = async () => {
    await page.evaluate(() => {
      const btn = [...document.querySelectorAll('.el-dialog__footer button')]
        .find((b) => (b.textContent || '').trim() === '立即验证')
      if (!btn) throw new Error('the 立即验证 button is not in the dialog footer')
      btn.click()
    })
  }
  const alertState = () =>
    page.evaluate(() => {
      const a = document.querySelector('.el-dialog__body .el-alert')
      if (!a) return { kind: '', title: '', desc: '' }
      return {
        kind: a.classList.contains('el-alert--success')
          ? 'success'
          : a.classList.contains('el-alert--error')
            ? 'error'
            : 'other',
        title: (a.querySelector('.el-alert__title')?.textContent || '').trim(),
        desc: (a.querySelector('.el-alert__description')?.textContent || '').trim(),
      }
    })
  const awaitTitle = (want) =>
    page.waitForFunction(
      (w) => {
        const a = document.querySelector('.el-dialog__body .el-alert')
        if (!a) return false
        return (a.querySelector('.el-alert__title')?.textContent || '').trim() === w
      },
      { timeout: SETTLE_DEADLINE_MS, polling: 60 },
      want,
    ).catch(() => null)

  // 1) a check that ran and passed: a success alert titled 通过, whose
  //    description carries the snake_case fields actually read (latency_ms
  //    and the gate name) — the DOM-level proof of the wire contract.
  await openDialog()
  await fillCmd('ok:systemctl is-active nginx')
  await runCheck()
  await awaitTitle('通过')
  let a = await alertState()
  check('a passed check renders 通过 with its latency and gate',
    a.kind === 'success' && a.title === '通过' && /\d+\s*ms/.test(a.desc) && a.desc.includes('ad-hoc'),
    JSON.stringify(a))

  // 2) a check that ran and FAILED: still a 200 — a verdict, not a rejection.
  //    Conflating the two would claim the engine judged a check it never ran.
  // Reopening between runs gives each request a dialog with no prior verdict.
  await closeDialog()
  await openDialog()
  await fillCmd('fail:systemctl status nx')
  await runCheck()
  await awaitTitle('未通过')
  a = await alertState()
  check('a failed check renders 未通过 (a verdict, not a rejection)',
    a.kind === 'error' && a.title === '未通过' && /\d+\s*ms/.test(a.desc),
    JSON.stringify(a))

  // 3) a request the system cannot honestly execute: 400, rendered as a
  //    request error — never as a gate verdict. The mock's refusal text
  //    starting with "gate verify:" is the marker the assertion keys on.
  await closeDialog()
  await openDialog()
  await fillCmd('reject:true')
  await runCheck()
  await page.waitForFunction(
    () => !!document.querySelector('.el-dialog__body .el-alert--error'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  ).catch(() => null)
  a = await alertState()
  check('a refused request renders an error, not 未通过',
    a.kind === 'error' && a.title.startsWith('gate verify:') && a.title !== '未通过',
    JSON.stringify(a))
  await closeDialog()

  check('no page errors during gate verify', page._errors.length === 0, JSON.stringify(page._errors))
  if (SHOTS) await page.screenshot({ path: `${SHOT_DIR}/monitor_gate_verify.png` })
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[5] the keyboard path moves a visible cursor and opens the row')
{
  const page = await newPage(browser)
  await open(page, '/changes')
  await page.keyboard.press('j')
  // Wait until the cursor EXISTS, then assert there is exactly one: waiting on
  // presence keeps "no cursor at all" distinguishable from "two cursors", which
  // a wait on the final count would erase.
  await page.waitForFunction(() => document.querySelectorAll('.lv-row-cursor').length > 0,
    { timeout: SETTLE_DEADLINE_MS, polling: 60 }).catch(() => null)
  const cursor = await page.evaluate(() => document.querySelectorAll('.lv-row-cursor').length)
  check('j paints a row cursor', cursor === 1, `cursors=${cursor}`)
  // The property here is "Enter navigates", so the effect is the measurement;
  // the old 900ms sleep was a budget nobody chose, and on a contended runner the
  // route change is still in flight when it expires. Same verdict, honest budget.
  await page.keyboard.press('Enter')
  await page.waitForFunction(() => location.pathname.includes('/changes/run-'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 }).catch(() => null)
  const onDetail = page.url().includes('/changes/run-')
  if (!onDetail) {
    // This failure does not go through waitForSettled, so settleDiagnosis never
    // runs for it — which is exactly why the 2026-12-09 chrome/windows run left
    // nothing but "url=/changes". Same rule as there: the page state must be in
    // the log, because it is gone by the time anyone reads the failure. Cursor
    // count and activeElement separate "the key never moved the cursor" from
    // "the cursor moved but the handler stood down" (typing target / overlay);
    // the body excerpt separates "still the list" from "back at login".
    const diag = await page.evaluate(() => {
      const active = document.activeElement
      const app = document.querySelector('#app') || document.body
      return {
        cursors: document.querySelectorAll('.lv-row-cursor').length,
        rows: document.querySelectorAll('.el-table__row').length,
        active: active ? active.tagName.toLowerCase() : null,
        activeId: active && active.id ? active.id : null,
        overlay: document.querySelector('.el-overlay') !== null,
        body: (((app && app.innerText) || '') + '').replace(/\s+/g, ' ').trim().slice(0, 200),
      }
    }).catch((err) => ({ error: String(err).slice(0, 120) }))
    console.log(`       keyboard diagnosis: ${JSON.stringify(diag)}`)
  }
  check('Enter opens the cursor row', onDetail, `url=${page.url()}`)
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[6] the day boundary follows the operator, not the server')
{
  const page = await newPage(browser)
  // newPage installs the request counter open() waits on; this second
  // installation wraps it and only records the trend URLs.
  // Install BEFORE the page loads: the request fires during mount, so an
  // interceptor attached afterwards observes nothing - and the check passes
  // for the wrong reason, or hangs, which is how this was found.
  // axios uses XMLHttpRequest in the browser, so open() is the transport to
  // watch, not fetch().
  await page.evaluateOnNewDocument(() => {
    window.__trendUrls = []
    const open = XMLHttpRequest.prototype.open
    XMLHttpRequest.prototype.open = function (m, u) {
      if (String(u).indexOf('change-trend') >= 0) window.__trendUrls.push(String(u))
      return open.apply(this, arguments)
    }
  })
  await open(page, '/changes')
  const seen = await page.evaluate(() => window.__trendUrls || [])
  const offset = /tz_offset=(-?[0-9]+)/
  check('the trend request carries tz_offset', seen.some((u) => offset.test(u)), JSON.stringify(seen))
  await page.waitForFunction(() =>
    document.querySelector('[data-testid="trend-scope"]')?.textContent?.includes('prod'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  ).catch(() => null)
  const defaultScope = await text(page, '[data-testid="trend-scope"]')
  check('the trend names the resolved default environment', defaultScope.includes('prod'), defaultScope)

  // Exercise the real Element Plus select. The old request contained a ternary
  // whose two branches were both undefined; checking only the API wrapper could
  // never catch that missing UI path.
  await page.click('[data-testid="trend-environment"] .el-select__wrapper')
  // Focus the filter input itself. Clicking the wrapper is not sufficient on
  // Firefox/Linux: the dropdown may open without the input receiving keyboard
  // focus, so typing never filters and Enter never chooses an option.
  const input = await page.waitForSelector('[data-testid="trend-environment"] .el-select__input', {
    timeout: SETTLE_DEADLINE_MS, visible: true,
  })
  if (!input) throw new Error('the trend filter input is not visible')
  await input.click()
  await page.keyboard.down('Control')
  await page.keyboard.press('A')
  await page.keyboard.up('Control')
  await page.keyboard.type('dev', { delay: 20 })
  await page.waitForFunction(() =>
    [...document.querySelectorAll('.el-select-dropdown__item')].some((el) =>
      el.textContent?.trim() === 'dev' && el.getClientRects().length > 0),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  )
  await page.keyboard.press('Enter')
  await page.waitForFunction(() =>
    (window.__trendUrls || []).some((u) => /[?&]env=dev(?:&|$)/.test(u)),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  )
  await page.waitForFunction(() =>
    document.querySelector('[data-testid="trend-scope"]')?.textContent?.includes('dev'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  )
  const selected = await page.evaluate(() => ({
    urls: window.__trendUrls || [],
    scope: document.querySelector('[data-testid="trend-scope"]')?.textContent || '',
  }))
  check('selecting an environment issues a scoped trend request',
    selected.urls.some((u) => /[?&]env=dev(?:&|$)/.test(u)), JSON.stringify(selected))
  check('and the chart names the selected environment', selected.scope.includes('dev'), selected.scope)
  await page.close()
}

console.log('\n[7] the cluster page explains the deployment it is on')
{
  const page = await newPage(browser)
  // Default (SQLite): the page says coordination is off instead of showing an
  // empty node list. 'Nothing here' and 'this deployment has nothing to show'
  // are different answers, and conflating them is the bug this repo keeps fixing.
  await open(page, '/cluster')
  const hint = await text(page, '.hint')
  check('sqlite deployment explains that coordination is off',
    hint.indexOf('未启用集群协调') >= 0, 'hint=' + JSON.stringify(hint.slice(0, 60)))
  const cards = await page.evaluate(() => document.querySelectorAll('.lv-panel.node').length)
  check('and shows no fake node cards', cards === 0, 'cards=' + cards)

  // Cluster mode (PG backend): one card per registered node, and an offline
  // node coloured bad rather than ok.
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=cluster')
  await open(page, '/cluster')
  const clusterCards = await page.evaluate(() => document.querySelectorAll('.lv-panel.node').length)
  check('cluster deployment renders one card per node', clusterCards === 3, 'cards=' + clusterCards)
  const offline = await page.evaluate(() => document.querySelectorAll('.node .lv-dot--bad').length)
  check('an offline node is coloured bad, not ok', offline === 1, 'offline=' + offline)

  // Declared capabilities render on the node card — the cluster_nodes column's
  // first reader. The PascalCase leak this fixes is why the assertion also
  // covers the field values: a node whose id/address render but whose
  // capabilities do not is the half-surfaced state.
  const caps = await page.evaluate(() =>
    [...document.querySelectorAll('.node')].map((card) => ({
      id: card.querySelector('.node__id')?.textContent?.trim() || '',
      caps: [...card.querySelectorAll('.node__cap')].map((c) => c.textContent?.trim() || ''),
      none: !!card.querySelector('.node__caps--none'),
    })),
  )
  const byId = Object.fromEntries(caps.map((c) => [c.id, c]))
  check('a node renders its declared capabilities', JSON.stringify(byId['node-a'].caps) === JSON.stringify(['shell', 'pkg', 'file']), JSON.stringify(caps))
  check('a node that declared none says so', byId['node-c'].none === true, JSON.stringify(caps))

  // Coordination ON with an empty registry. The storage axis cannot express
  // this deployment: postgres + no nodes looked exactly like a deliberate
  // single-node server, so the one sentence an operator needed — "your master
  // never registered" — was the one the wire could not carry.
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=cluster-empty')
  await open(page, '/cluster')
  const emptyHint = await text(page, '.hint')
  check('a cluster with an empty registry is reported as one',
    emptyHint.indexOf('节点注册表为空') >= 0, 'hint=' + JSON.stringify(emptyHint.slice(0, 80)))
  check('and does not borrow the coordination-off sentence',
    emptyHint.indexOf('未启用集群协调') < 0, 'hint=' + JSON.stringify(emptyHint.slice(0, 80)))
  const emptyCards = await page.evaluate(() => document.querySelectorAll('.lv-panel.node').length)
  check('an empty registry renders no node cards', emptyCards === 0, 'cards=' + emptyCards)

  // Node cards only exist while coordination is on, so the capability axis has
  // to be exercised in cluster mode — asserting a filter against the sqlite
  // deployment would read `[]` and look like a working filter.
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=cluster')

  // Capability filtering. The registry has always STORED a per-node capability
  // list and nothing in the product could ask about it, so "do we have any node
  // that can run pkg" was unanswerable while looking answerable. The filter is
  // driven through the URL (the page seeds it from ?capability=, like the changes
  // board's ?q=), which is both shareable and free of synthetic typing.
  await open(page, '/cluster?capability=pkg')
  const pkgCards = await page.evaluate(() =>
    [...document.querySelectorAll('.lv-panel.node .node__id')].map((e) => (e.textContent || '').trim()),
  )
  check('the capability filter narrows to the nodes declaring it',
    JSON.stringify(pkgCards) === JSON.stringify(['node-a']), JSON.stringify(pkgCards))

  // The counts next to a filtered list are NOT filtered: assignments are placed
  // by load, never by capability. A page that left that unstated would imply the
  // scheduler honours declarations. Scoped to the caveat span: the page has
  // several section titles and the first one belongs to the batch panel.
  const caveat = await text(page, '.lv-section-title .lv-panel__hint')
  check('a filtered page says the assignment counts stay deployment-wide',
    caveat.indexOf('全部署口径') >= 0 && caveat.indexOf('不按能力') >= 0, 'caveat=' + JSON.stringify(caveat))

  await open(page, '/cluster?capability=nonexistent')
  const noMatchHint = await text(page, '.hint')
  check('a no-match filter is described as a declaration gap, not an empty registry',
    noMatchHint.indexOf('没有节点声明能力') >= 0 && noMatchHint.indexOf('节点注册表为空') < 0,
    'hint=' + JSON.stringify(noMatchHint.slice(0, 80)))
  const noMatchCards = await page.evaluate(() => document.querySelectorAll('.lv-panel.node').length)
  check('and shows no node cards', noMatchCards === 0, 'cards=' + noMatchCards)

  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__mode?mode=ok')
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[7z] StartChange retries a lost acceptance with the same durable key')
{
  const page = await newPage(browser)
  await page.evaluateOnNewDocument(() => {
    window.__startCalls = JSON.parse(sessionStorage.getItem('browserStartCalls') || '[]')
    const nativeOpen = XMLHttpRequest.prototype.open
    const nativeSend = XMLHttpRequest.prototype.send
    XMLHttpRequest.prototype.open = function () {
      this.__startURL = String(arguments[1] || '')
      return nativeOpen.apply(this, arguments)
    }
    XMLHttpRequest.prototype.send = function () {
      if (this.__startURL.endsWith('/start')) {
        window.__startCalls.push(String(arguments[0] || '{}'))
        sessionStorage.setItem('browserStartCalls', JSON.stringify(window.__startCalls))
      }
      return nativeSend.apply(this, arguments)
    }
  })
  const clickButton = async (label) => {
    await page.waitForFunction((t) =>
      [...document.querySelectorAll('.detail__actions button')].some((b) =>
        (b.textContent || '').trim() === t && !b.disabled && b.getClientRects().length > 0),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 }, label)
    await page.evaluate((t) => {
      const btn = [...document.querySelectorAll('.detail__actions button')].find((b) =>
        (b.textContent || '').trim() === t && !b.disabled && b.getClientRects().length > 0)
      if (!btn) throw new Error('the ' + t + ' button is not actionable')
      btn.click()
    }, label)
  }
  const confirmStart = async () => {
    await page.waitForFunction(() =>
      [...document.querySelectorAll('.el-message-box button')].some((b) =>
        (b.textContent || '').trim() === '开始执行' && !b.disabled && b.getClientRects().length > 0),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 })
    await page.evaluate(() => {
      // Message boxes stay mounted and the old one can remain visible during
      // its closing transition. The newest confirmation is appended last.
      const btn = [...document.querySelectorAll('.el-message-box button')].reverse().find((b) =>
        (b.textContent || '').trim() === '开始执行' && !b.disabled && b.getClientRects().length > 0)
      if (!btn) throw new Error('the visible StartChange confirmation is missing')
      btn.click()
    })
  }
  const calls = async () => page.evaluate(() => window.__startCalls.map((raw) => JSON.parse(raw)))
  const hasStartButton = async () => page.evaluate(() =>
    [...document.querySelectorAll('.detail__actions button')].some((b) =>
      (b.textContent || '').trim() === '开始执行' && !b.disabled && b.getClientRects().length > 0))
  const actionState = async () => page.evaluate(() => ({
    startVisible: [...document.querySelectorAll('.detail__actions button')].some((b) =>
      (b.textContent || '').trim() === '开始执行' && !b.disabled && b.getClientRects().length > 0),
    text: (document.querySelector('.detail__actions')?.textContent || '').replace(/\s+/g, ' ').trim(),
    statusText: (document.querySelector('.detail .el-descriptions')?.textContent || '').replace(/\s+/g, ' ').trim(),
    detailText: (document.querySelector('.detail')?.textContent || '').replace(/\s+/g, ' ').trim(),
  }))

  await open(page, '/changes/run-1004')
  check('an approved run with a stored plan offers StartChange', await hasStartButton(), 'no 开始执行 button')
  await clickButton('开始执行')
  await confirmStart()
  await page.waitForFunction(() => window.__startCalls.length === 1,
    { timeout: SETTLE_DEADLINE_MS, polling: 60 })
  await waitForSettled(page, 'StartChange lost first response')
  const afterLoss = await calls()
  check('the lost acceptance was attempted once', afterLoss.length === 1, JSON.stringify(afterLoss))
  check('a lost acceptance remains retryable, not a fabricated failure', await hasStartButton(), 'start button disappeared')
  const warning = await text(page, 'body')
  check('the lost response is reported as unknown', warning.includes('开始执行结果未知'), warning.slice(-300))

  await clickButton('开始执行')
  await confirmStart()
  await page.waitForFunction(() => window.__startCalls.length === 2,
    { timeout: SETTLE_DEADLINE_MS, polling: 60 })
  await waitForSettled(page, 'StartChange same-key retry')
  const afterRetry = await calls()
  check('the retry uses exactly one more request', afterRetry.length === 2, JSON.stringify(afterRetry))
  check('both attempts carry the same idempotency key',
    afterRetry.length === 2 && afterRetry[0].idempotencyKey === afterRetry[1].idempotencyKey,
    JSON.stringify(afterRetry))
  check('both attempts preserve the approval gate',
    afterRetry.every((call) => call.autoApprove === false), JSON.stringify(afterRetry))
  const acceptedState = await actionState()
  check('acceptance moves the detail to running, not a terminal verdict',
    !acceptedState.startVisible && acceptedState.statusText.includes('执行中'), JSON.stringify(acceptedState))

  await open(page, '/changes/run-1004')
  check('a running reload cannot submit another execution',
    !(await hasStartButton()) && (await calls()).length === 2, JSON.stringify(await calls()))
  const stored = await page.evaluate(() => JSON.parse(localStorage.getItem('levee.start.v1.run-1004') || '{}'))
  check('the running reconnect keeps its durable key', stored.key === afterRetry[0].idempotencyKey, JSON.stringify(stored))
  await page.close()
}

// ---------------------------------------------------------------------------
console.log('\n[8] the remediation wizard previews first and commits only on confirmation')
{
  const page = await newPage(browser)
  // A clean log, so the counts below are this scenario's and not a previous
  // run's leftovers.
  await page.evaluate((u) => fetch(u, { mode: 'cors' }), MOCK + '/__rollback-log?reset=1')
  await open(page, '/changes/run-1001')

  const rollbackLog = async () =>
    page.evaluate(async (u) => (await fetch(u, { mode: 'cors' })).json(), MOCK + '/__rollback-log')
  const kinds = async () => (await rollbackLog()).calls.map((c) => c.kind)
  const clickButton = async (label) => {
    await page.evaluate((t) => {
      const btn = [...document.querySelectorAll('button')].find((b) => (b.textContent || '').trim() === t)
      if (!btn) throw new Error('the ' + t + ' button is not on the page')
      btn.click()
    }, label)
  }
  const waitForBox = async () => {
    await page.waitForFunction(
      () => !!document.querySelector('.el-message-box'),
      { timeout: SETTLE_DEADLINE_MS, polling: 60 },
    ).catch(() => null)
  }
  const boxText = async () => text(page, '.el-message-box')

  // The button is offered only where the server would accept a rollback
  // (isRemediableStatus: rolled_back_partial / rollback_incomplete).
  const offered = await page.evaluate(() =>
    [...document.querySelectorAll('button')].some((b) => (b.textContent || '').trim() === '补救未完成的回滚'))
  check('a change whose rollback did not finish offers the remediation', offered, 'no 补救未完成的回滚 button')

  // First click: the wizard asks for a PREVIEW and shows the evidence.
  await clickButton('补救未完成的回滚')
  await waitForBox()
  const dialog = await boxText()
  check('the dialog names the hosts that would be compensated',
    dialog.indexOf('2 台待补偿') >= 0 && dialog.indexOf('10.0.1.11') >= 0,
    'dialog=' + JSON.stringify(dialog.slice(0, 160)))
  check('the dialog names the hosts that would be left alone',
    dialog.indexOf('1 台将跳过') >= 0 && dialog.indexOf('10.0.1.13') >= 0,
    'dialog=' + JSON.stringify(dialog.slice(0, 160)))

  // THE assertion this scenario exists for: showing the evidence must not
  // have performed the rollback. Before the server honoured dry_run, the
  // preview dispatched the compensations and then the dialog reported the
  // already-executed hosts as "still to do".
  const afterPreview = await kinds()
  check('the preview did not commit', afterPreview.filter((k) => k === 'commit').length === 0,
    'calls=' + JSON.stringify(afterPreview))
  check('the endpoint was asked for a preview', afterPreview.filter((k) => k === 'preview').length === 1,
    'calls=' + JSON.stringify(afterPreview))

  // Cancelling must leave nothing behind either.
  await clickButton('取消')
  await page.waitForFunction(
    () => !document.querySelector('.el-message-box'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  ).catch(() => null)
  const afterCancel = await kinds()
  check('cancelling the dialog commits nothing',
    afterCancel.filter((k) => k === 'commit').length === 0,
    'calls=' + JSON.stringify(afterCancel))

  // And confirming commits — once, as a call AFTER the preview.
  await clickButton('补救未完成的回滚')
  await waitForBox()
  await clickButton('现在补')
  await page.waitForFunction(
    () => !document.querySelector('.el-message-box'),
    { timeout: SETTLE_DEADLINE_MS, polling: 60 },
  ).catch(() => null)
  const afterConfirm = await kinds()
  check('confirming commits exactly once',
    afterConfirm.filter((k) => k === 'commit').length === 1,
    'calls=' + JSON.stringify(afterConfirm))
  check('the commit came after a preview, never instead of one',
    afterConfirm.length === 3 && afterConfirm[0] === 'preview' && afterConfirm[2] === 'commit',
    'calls=' + JSON.stringify(afterConfirm))
  if (SHOTS) await page.screenshot({ path: `${SHOT_DIR}/rollback_remediation.png` })
  await page.close()
}

console.log(`\nbrowser-check: ${failures.length === 0 ? 'ALL PASS' : failures.length + ' FAILED'}`)
if (failures.length) {
  for (const f of failures) console.log('  - ' + f)
}
// The settle notes are printed here, not only where they happen. They used to
// be collected into an array that nothing ever read — recorded and discarded.
// They matter most exactly when something failed: each one states that an
// assertion downstream of it read the DOM before the page had settled, which is
// the first thing to check before believing a failure is a product regression.
if (notes.length) {
  console.log(`\n${notes.length} settle note(s) — an assertion after one of these read an unsettled page:`)
  for (const n of notes) console.log('  ' + n)
}
await browser.close()
process.exit(failures.length === 0 ? 0 : 1)
