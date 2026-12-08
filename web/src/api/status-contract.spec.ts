import { describe, expect, it, vi } from 'vitest'

import { COLD_IMPORT_TIMEOUT } from '@/test/coldImport'

async function statusFrom(wire: Record<string, unknown>) {
  vi.resetModules()
  const mod = await import('./index')
  const client = await import('./client')
  client.axiosClient.defaults.adapter = async (config) => ({
    data: structuredClone(wire),
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  })
  return mod.systemApi.status()
}

const healthy = {
  status: 'healthy',
  uptimeSeconds: '42',
  storeType: 'sqlite',
  warnings: [],
  controlPlaneReachable: true,
  runCountsAvailable: true,
}

describe('systemApi.status protojson scalar defaults', { timeout: COLD_IMPORT_TIMEOUT }, () => {
  it('turns omitted zero run counts into real zeros when the counts are available', async () => {
    const status = await statusFrom(healthy)
    expect(status.activeRuns).toBe(0)
    expect(status.pausedRuns).toBe(0)
  })

  it('preserves nonzero counts and does not invent omitted fields', async () => {
    const status = await statusFrom({ ...healthy, activeRuns: 3, pausedRuns: 1 })
    expect(status.activeRuns).toBe(3)
    expect(status.pausedRuns).toBe(1)
    expect(status).not.toHaveProperty('partitionReason')
  })

  it.each([
    { controlPlaneReachable: false, runCountsAvailable: false },
    { controlPlaneReachable: true, runCountsAvailable: false },
  ])('does not turn unknown counts into zeros: %j', async (markers) => {
    const status = await statusFrom({ ...healthy, ...markers })
    expect(status.activeRuns).toBeUndefined()
    expect(status.pausedRuns).toBeUndefined()
  })
})
