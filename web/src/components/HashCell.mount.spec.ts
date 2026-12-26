import { afterEach, describe, expect, it } from 'vitest'

import HashCell from './HashCell.vue'
import { axeViolations, mount, type Mounted } from '@/test/mount'

let mounted: Mounted | null = null

afterEach(() => {
  mounted?.unmount()
  mounted = null
})

const FULL = 'a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4'

describe('HashCell (mounted)', () => {
  it('middle-elides a long hash (head 8, tail 6) and keeps the full value in title', () => {
    mounted = mount(HashCell, { value: FULL })
    const el = mounted.container.querySelector('.hash') as HTMLElement
    expect(el.textContent?.trim()).toBe('a1b2c3d4…d2e3f4')
    expect(el.getAttribute('title')).toBe(FULL)
    expect(el.classList.contains('hash--empty')).toBe(false)
  })

  it('renders short values whole', () => {
    mounted = mount(HashCell, { value: 'abc123' })
    expect(mounted.container.querySelector('.hash')?.textContent?.trim()).toBe('abc123')
  })

  it('renders the genesis placeholder for an empty hash and explains it in title', () => {
    mounted = mount(HashCell, { value: '' })
    const el = mounted.container.querySelector('.hash') as HTMLElement
    expect(el.textContent?.trim()).toBe('—')
    expect(el.classList.contains('hash--empty')).toBe(true)
    expect(el.getAttribute('title')).toBe('未封链（该行还没有链哈希）')
  })

  it('passes axe', async () => {
    mounted = mount(HashCell, { value: FULL })
    expect(await axeViolations(mounted.container)).toEqual([])
  })
})
