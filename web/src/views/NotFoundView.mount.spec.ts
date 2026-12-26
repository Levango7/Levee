import { describe, expect, it, vi } from 'vitest'
import ElementPlus from 'element-plus'
import { createMemoryHistory, createRouter } from 'vue-router'

import NotFoundView from './NotFoundView.vue'
import { mount, type Mounted } from '@/test/mount'

// View-level mount test for the SPA 404 page: renders the real view (Element
// Plus installed, memory router) and asserts the two actions drive the router
// rather than being inert buttons. Structural guards can see the strings in the
// template; only mounting sees the click wiring.

const emptyRoute = { render: () => null }

describe('NotFoundView (view-level mount)', () => {
  it('renders the 404 copy and routes home / back from its buttons', async () => {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/', component: emptyRoute },
        { path: '/:pathMatch(.*)*', component: emptyRoute },
      ],
    })
    await router.push('/not-a-page')
    await router.isReady()
    const push = vi.spyOn(router, 'push')
    const back = vi.spyOn(router, 'back')

    const mounted: Mounted = mount(NotFoundView, {}, undefined, (app) => {
      app.use(ElementPlus)
      app.use(router)
    })

    expect(mounted.container.querySelector('.not-found__code')?.textContent).toBe('404')
    expect(mounted.container.querySelector('.not-found__title')?.textContent).toBe('页面不存在')
    const buttons = [...mounted.container.querySelectorAll('button')]
    expect(buttons.map((b) => b.textContent?.trim())).toEqual(['返回变更看板', '返回上一页'])

    buttons[0]?.click()
    expect(push).toHaveBeenCalledWith('/')
    buttons[1]?.click()
    expect(back).toHaveBeenCalledTimes(1)

    mounted.unmount()
  })
})
