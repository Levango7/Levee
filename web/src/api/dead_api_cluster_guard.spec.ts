import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// dead_api_cluster_guard.spec.ts — five exports in
// web/src/api/index.ts are declared but have ZERO importers
// repo-wide:
//
//   AgentRecord, RemoveAgentReply, agentsApi
//   AlertStatusReply, alertsApi
//
// Why this guard exists: an exported API object implies the
// console can manage agents and poll alert status. It cannot —
// the agent-management and alert-status endpoints are served
// by the gateway but no view imports these symbols (AlertsView
// consumes the alert stream via composables/useAlertStream.ts,
// not alertsApi). A contributor scanning api/index.ts would
// conclude the cluster is wired.
//
// This guard pins the zero-importer state so the cluster
// cannot silently revive: the moment any module imports one of
// these symbols, the guard goes red and the cluster is either
// real (keep, retire this guard's claim) or removed.
//
// DELETING the dead cluster is an owner decision (it must
// regenerate web/src/api/__contract__/wire.json and the
// wireContract.spec.ts snapshot in the same commit, because
// the REST /agents endpoint still exists) and is NOT done here.

// The definition file itself is the only place these symbols
// may appear; every other file must not reference them.
// Test files are excluded (the wire-contract spec names
// AgentRecord as an endpoint fixture, not an importer), the
// same way the Go guard excludes _test.go.
const DEFINITION_FILE = 'index.ts'
const isTestFile = (f: string) => f.endsWith('.spec.ts') || f.endsWith('.test.ts')

// The five dead exports this guard polices.
const deadClusterSymbols = [
  'agentsApi',
  'alertsApi',
  'AgentRecord',
  'RemoveAgentReply',
  'AlertStatusReply',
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

describe('dead agent/alert API cluster has no importer', () => {
  it('no module outside api/index.ts references the five dead symbols', () => {
    // web/src/api is this spec's directory; web/src is one level up.
    const srcRoot = join(__dirname, '..')
    const files = collectSourceFiles(srcRoot).filter(
      (f) =>
        !f.endsWith(DEFINITION_FILE) &&
        !f.endsWith('dead_api_cluster_guard.spec.ts') &&
        !isTestFile(f),
    )
    expect(files.length, 'the scan must read a meaningful file set').toBeGreaterThan(50)

    let referencedAnchor = false
    for (const file of files) {
      const text = readFileSync(file, 'utf8')
      if (text.includes(usedApiAnchor)) referencedAnchor = true
      for (const symbol of deadClusterSymbols) {
        expect(
          text.includes(symbol),
          `${file} references ${symbol}: the dead agent/alert API cluster has an importer — wire it deliberately or remove it; this guard keeps the gap visible`,
        ).toBe(false)
      }
    }
    expect(
      referencedAnchor,
      'the scan must see a used api object (changesApi) — a scan that matches nothing would pass vacuously',
    ).toBe(true)
  })

  it('the five symbols still exist in the definition file (guard is not vacuously green because they vanished)', () => {
    const def = readFileSync(join(__dirname, DEFINITION_FILE), 'utf8')
    for (const symbol of deadClusterSymbols) {
      expect(def.includes(symbol), `${symbol} must still be declared in api/index.ts`).toBe(true)
    }
  })
})
