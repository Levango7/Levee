// Minimal component-mount helper.
//
// This repo has no @vue/test-utils on purpose: its current release drags in
// js-beautify / glob / minimatch, which trip the moderate+ `npm audit` gate in
// ci.yml, and the audit gate is worth more than the convenience wrapper. Vue's
// own createApp mounts into a real jsdom container just as well.
import { createApp, h, type App, type Component, type VNode } from 'vue'
import axe from 'axe-core'

export interface Mounted {
  container: HTMLElement
  unmount(): void
}

/**
 * Mounts `component` into a fresh jsdom container.
 *
 * `install` runs before mount so view-level tests can register the plugins the
 * real app registers (Element Plus, global icon components, the router).
 */
export function mount(
  component: Component,
  props: Record<string, unknown> = {},
  slots?: Record<string, () => VNode | string>,
  install?: (app: App) => void,
): Mounted {
  const container = document.createElement('div')
  document.body.appendChild(container)
  const app = createApp({ render: () => h(component, props, slots) })
  install?.(app)
  app.mount(container)
  return {
    container,
    unmount() {
      app.unmount()
      container.remove()
    },
  }
}

// axe-core evaluates the DOM/ARIA contract, not paint. jsdom has no layout
// engine, so color-contrast cannot be answered truthfully there and is the
// only rule disabled; everything else stays a real gate (missing button names,
// invalid ARIA, landmark/structure rules, ...). Returns readable violations.
export async function axeViolations(container: Element): Promise<string[]> {
  const results = await axe.run(container, {
    rules: {
      'color-contrast': { enabled: false },
    },
  })
  return results.violations.map((v) => `${v.id}: ${v.help} (${v.nodes.length} node(s))`)
}
