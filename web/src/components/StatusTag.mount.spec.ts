import { afterEach, describe, expect, it } from 'vitest'

import StatusTag from './StatusTag.vue'
import { STATUS_LABEL } from '@/utils/format'
import type { ChangeStatus } from '@/types/levee'
import { axeViolations, mount, type Mounted } from '@/test/mount'

// Mounted-render guards for StatusTag (the old specs in this repo were
// source-text guards; these actually render the component into jsdom).
// The lib does not export TONE_BY_STATUS, so the expected tone per status is
// restated here as the contract: a refactor that silently recolours "failed"
// or "rollback_incomplete" turns this red.

const TONE: Record<ChangeStatus, string> = {
  draft: 'idle',
  planned: 'idle',
  pending: 'warn',
  approved: 'live',
  running: 'live',
  paused: 'warn',
  completed: 'ok',
  archived: 'idle',
  cancelled: 'idle',
  rejected: 'bad',
  failed: 'bad',
  interrupted: 'bad',
  rollback_incomplete: 'bad',
  rolled_back: 'warn',
  rolled_back_partial: 'warn',
}

let mounted: Mounted | null = null

afterEach(() => {
  mounted?.unmount()
  mounted = null
})

describe('StatusTag (mounted)', () => {
  for (const status of Object.keys(TONE) as ChangeStatus[]) {
    it(`renders ${status} with its label and tone`, () => {
      mounted = mount(StatusTag, { status })
      const root = mounted.container.querySelector('.status') as HTMLElement
      expect(root).toBeTruthy()
      expect(root.classList.contains(`status--${TONE[status]}`)).toBe(true)
      expect(root.classList.contains('status--pill')).toBe(true)
      expect(mounted.container.querySelector('.status__label')?.textContent).toBe(STATUS_LABEL[status])
    })
  }

  it('marks the running dot as live and leaves every other status non-live', () => {
    mounted = mount(StatusTag, { status: 'running' })
    expect(mounted.container.querySelector('.lv-dot')?.classList.contains('lv-dot--live')).toBe(true)
    mounted.unmount()

    mounted = mount(StatusTag, { status: 'completed' })
    const dot = mounted.container.querySelector('.lv-dot') as HTMLElement
    expect(dot.classList.contains('lv-dot--live')).toBe(false)
    expect(dot.classList.contains('lv-dot--ok')).toBe(true)
  })

  it('honours the plain variant', () => {
    mounted = mount(StatusTag, { status: 'pending', variant: 'plain' })
    const root = mounted.container.querySelector('.status') as HTMLElement
    expect(root.classList.contains('status--plain')).toBe(true)
    expect(root.classList.contains('status--pill')).toBe(false)
  })

  it('falls back to the neutral tone and the raw label for an unknown status', () => {
    mounted = mount(StatusTag, { status: 'mystery' as ChangeStatus })
    const root = mounted.container.querySelector('.status') as HTMLElement
    expect(root.classList.contains('status--idle')).toBe(true)
    expect(mounted.container.querySelector('.status__label')?.textContent).toBe('mystery')
  })

  it('passes axe (no colour contrast; jsdom has no layout)', async () => {
    mounted = mount(StatusTag, { status: 'rollback_incomplete' })
    expect(await axeViolations(mounted.container)).toEqual([])
  })
})
