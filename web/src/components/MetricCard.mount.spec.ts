import { afterEach, describe, expect, it, vi } from 'vitest'

import MetricCard from './MetricCard.vue'
import { axeViolations, mount, type Mounted } from '@/test/mount'

let mounted: Mounted | null = null

afterEach(() => {
  mounted?.unmount()
  mounted = null
})

describe('MetricCard (mounted)', () => {
  it('renders a static div with label, value, footnote and tone accent by default', () => {
    mounted = mount(MetricCard, { label: '变更总数', value: 12, footnote: '近 7 天', tone: 'accent' })
    const root = mounted.container.querySelector('.lv-metric') as HTMLElement
    expect(root.tagName).toBe('DIV')
    expect(root.getAttribute('type')).toBeNull()
    expect(mounted.container.querySelector('.lv-metric__label')?.textContent).toBe('变更总数')
    expect(mounted.container.querySelector('.lv-metric__value')?.textContent).toBe('12')
    expect(mounted.container.querySelector('.lv-metric__foot')?.textContent).toBe('近 7 天')
    expect(mounted.container.querySelector('.metric-accent--accent')).toBeTruthy()
  })

  it('renders a real button when interactive and emits select on click only then', () => {
    const onSelect = vi.fn()
    mounted = mount(MetricCard, { label: '待审批', value: 3, interactive: true, selected: true, onSelect })
    const root = mounted.container.querySelector('.lv-metric') as HTMLElement
    expect(root.tagName).toBe('BUTTON')
    expect(root.getAttribute('type')).toBe('button')
    expect(root.classList.contains('lv-metric--interactive')).toBe(true)
    expect(root.classList.contains('lv-metric--selected')).toBe(true)
    root.click()
    expect(onSelect).toHaveBeenCalledTimes(1)
    mounted.unmount()

    const inactive = vi.fn()
    mounted = mount(MetricCard, { label: '已完成', value: 9, onSelect: inactive })
    ;(mounted.container.querySelector('.lv-metric') as HTMLElement).click()
    expect(inactive).not.toHaveBeenCalled()
  })

  it('passes axe for the interactive button (needs an accessible name)', async () => {
    mounted = mount(MetricCard, { label: '待审批', value: 3, interactive: true })
    expect(await axeViolations(mounted.container)).toEqual([])
  })
})
