import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// dead_api_cluster_guard.spec.ts — three exports in
// web/src/api/index.ts were declared but had ZERO callers
// repo-wide and have been REMOVED:
//
//   agentsApi, alertsApi, RemoveAgentReply
//
// (AgentRecord and AlertStatusReply stay: they are the DTO
// contracts wireContract.spec.ts pins against the wire
// snapshot — agents.rootDto and alert-status.dto — so they
// are consumed, not dead.)
//
// Why this guard exists: an exported API object implied the
// console could manage agents and poll alert status. It
// could not — the agent-management and alert-status
// endpoints are served by the gateway, but no view called
// these helpers (AlertsView consumes the alert stream via
// composables/useAlertStream.ts, not alertsApi). The helpers
// were removed; this guard pins the removal so the dead
// cluster cannot silently revive: the moment any module
// re-declares or re-imports one of these symbols, the guard
// goes red and the cluster is either real (wire it
// deliberately, retire this guard's claim) or removed again.

// Test files are excluded from the symbol scan (the
// wire-contract spec names DTO types as fixtures, not
// importers), the same way the Go guard excludes _test.go.
const isTestFile = (f: string) => f.endsWith('.spec.ts') || f.endsWith('.test.ts')

// The three removed exports this guard polices.
const deadClusterSymbols = [
  'agentsApi',
  'alertsApi',
  'RemoveAgentReply',
]

// A used api object, so the scan is proven to reach importing
// files (a scan that matched nothing because it read no files
// would otherwise pass vacuously).
const usedApiAnchor = 'changesApi'

function collectSourceFiles(dir: string, out: string[] = []): string[] {
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry)
    if (statSync(full).isDirectory()) {
      collectSourceFiles(full, out)
      continue
    }
    if (full.endsWith('.ts') || full.endsWith('.vue')) {
      out.push(full)
    }
  }
  return out
}

describe('dead agent/alert API cluster stays removed', () => {
  it('no module references the three removed symbols', () => {
    // web/src/api is this spec's directory; web/src is one level up.
    // index.ts itself is scanned: re-declaring a removed helper there
    // must trip this guard.
    const srcRoot = join(__dirname, '..')
    const files = collectSourceFiles(srcRoot).filter(
      (f) => !isTestFile(f),
    )
    expect(files.length, 'the scan must read a meaningful file set').toBeGreaterThan(50)

    let referencedAnchor = false
    for (const file of files) {
      const text = readFileSync(file, 'utf8')
      if (text.includes(usedApiAnchor)) referencedAnchor = true
      for (const symbol of deadClusterSymbols) {
        expect(
          text.includes(symbol),
          `${file} references ${symbol}: the dead agent/alert API cluster was removed — re-declaring it requires a real caller and a deliberate wire decision (this guard's claim retires in the same commit); this guard keeps the removal visible`,
        ).toBe(false)
      }
    }
    expect(
      referencedAnchor,
      'the scan must see a used api object (changesApi) — a scan that matches nothing would pass vacuously',
    ).toBe(true)
  })
})
