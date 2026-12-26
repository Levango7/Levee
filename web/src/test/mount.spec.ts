import { describe, expect, it } from 'vitest'

import { axeViolations } from './mount'

// Negative control for the a11y helper: an empty violation list from a leaf
// component must mean "the component is clean", not "axe never ran". An
// unlabelled button is the canonical violation axe catches without layout.
describe('axeViolations helper', () => {
  it('detects a real violation (button with no accessible name)', async () => {
    const el = document.createElement('div')
    el.innerHTML = '<button type="button"></button>'
    document.body.appendChild(el)
    const violations = await axeViolations(el)
    el.remove()
    expect(violations.length).toBeGreaterThan(0)
    expect(violations.some((v) => v.startsWith('button-name'))).toBe(true)
  })
})
