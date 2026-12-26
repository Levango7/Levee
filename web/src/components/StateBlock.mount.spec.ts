import { afterEach, describe, expect, it, vi } from 'vitest'

import StateBlock from './StateBlock.vue'
import { axeViolations, mount, type Mounted } from '@/test/mount'

let mounted: Mounted | null = null

afterEach(() => {
  mounted?.unmount()
  mounted = null
})

describe('StateBlock (mounted)', () => {
  it('renders each tier as a role=status surface with its own title', () => {
    const titles = { empty: '没有数据', error: '加载失败', forbidden: '没有权限查看' } as const
    for (const tier of ['empty', 'error', 'forbidden'] as const) {
      mounted = mount(StateBlock, { tier })
      const root = mounted.container.querySelector('.state') as HTMLElement
      expect(root.getAttribute('role')).toBe('status')
      expect(root.classList.contains(`state--${tier}`)).toBe(true)
      expect(mounted.container.querySelector('.state__title')?.textContent).toBe(titles[tier])
      mounted.unmount()
    }
  })

  it('error tier renders the retry button and emits retry', () => {
    const onRetry = vi.fn()
    mounted = mount(StateBlock, { tier: 'error', message: 'boom', onRetry })
    expect(mounted.container.querySelector('.state__message')?.textContent).toBe('boom')
    const btn = mounted.container.querySelector('.state__btn--primary') as HTMLButtonElement
    expect(btn.textContent?.trim()).toBe('重试')
    btn.click()
    expect(onRetry).toHaveBeenCalledTimes(1)
  })

  it('error tier honours a custom retryLabel', () => {
    mounted = mount(StateBlock, { tier: 'error', retryLabel: '再试一次' })
    expect(mounted.container.querySelector('.state__btn--primary')?.textContent?.trim()).toBe('再试一次')
  })

  it('empty tier only offers an action when actionLabel or a slot is given', () => {
    const onAction = vi.fn()
    mounted = mount(StateBlock, { tier: 'empty', actionLabel: '清除筛选条件', onAction })
    const btn = mounted.container.querySelector('.state__btn:not(.state__btn--primary)') as HTMLButtonElement
    expect(btn.textContent?.trim()).toBe('清除筛选条件')
    btn.click()
    expect(onAction).toHaveBeenCalledTimes(1)
    mounted.unmount()

    mounted = mount(StateBlock, { tier: 'empty' })
    expect(mounted.container.querySelector('.state__actions')).toBeNull()
  })

  it('forbidden tier quotes the reason and offers no retry button', () => {
    mounted = mount(StateBlock, { tier: 'forbidden', message: 'session belongs to another user' })
    expect(mounted.container.querySelector('.state__message')?.textContent).toBe('session belongs to another user')
    expect(mounted.container.querySelector('.state__actions')).toBeNull()
  })

  it('passes axe for all three tiers', async () => {
    for (const tier of ['empty', 'error', 'forbidden'] as const) {
      mounted = mount(StateBlock, { tier, message: 'x', hint: '下一步' })
      expect(await axeViolations(mounted.container)).toEqual([])
      mounted.unmount()
      mounted = null
    }
  })
})
