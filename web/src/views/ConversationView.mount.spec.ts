import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, nextTick, type App } from 'vue'
import ElementPlus from 'element-plus'
import * as ElementPlusIconsVue from '@element-plus/icons-vue'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import ConversationView from './ConversationView.vue'
import { conversationApi, type ConversationMessageDTO, type ConversationSessionDTO } from '@/api'
import { mount, type Mounted } from '@/test/mount'

// View-level mount test (renders the real view with Element Plus, the global
// icon set and a memory router installed, and drives it through a mocked
// conversationApi). The sibling ConversationView.spec.ts is a source-text
// guard; this one executes the component: the session list, the open/close
// paths, the reviewing -> promoted recommendation bridge, and the error tier
// with its retry.

vi.mock('@/api', () => ({
  conversationApi: {
    listSessions: vi.fn(),
    newSession: vi.fn(),
    getSession: vi.fn(),
    sendMessage: vi.fn(),
    closeSession: vi.fn(),
  },
}))

const flush = async (): Promise<void> => {
  await new Promise((resolve) => setTimeout(resolve, 0))
  await nextTick()
  await flushMicrotasks()
}
const flushMicrotasks = async (): Promise<void> => {
  await Promise.resolve()
  await Promise.resolve()
}

const emptyRoute = defineComponent({ render: () => null })

function makeRouter(): Router {
  return createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/', component: emptyRoute },
      { path: '/changes/:id', component: emptyRoute },
    ],
  })
}

function installApp(app: App): void {
  for (const [name, component] of Object.entries(ElementPlusIconsVue)) app.component(name, component)
  app.use(ElementPlus)
  app.use(makeRouter())
}

let mounted: Mounted | null = null

beforeEach(() => {
  vi.clearAllMocks()
})

afterEach(() => {
  mounted?.unmount()
  mounted = null
})

const msg = (over: Partial<ConversationMessageDTO> & { content: string }): ConversationMessageDTO => ({
  id: 'm-1',
  role: 'assistant',
  timestamp: '2026-01-01T00:00:00Z',
  ...over,
})

const session = (over: Partial<ConversationSessionDTO> = {}): ConversationSessionDTO => ({
  id: 'sess-11112222',
  user_id: 'operator',
  state: 'done',
  messages: [],
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
  ...over,
})

const buttonByText = (root: HTMLElement, label: string): HTMLButtonElement => {
  const found = [...root.querySelectorAll('button')].find((b) => (b.textContent || '').includes(label))
  if (!found) throw new Error(`no button containing ${JSON.stringify(label)}; got ${[...root.querySelectorAll('button')].map((b) => JSON.stringify(b.textContent?.trim())).join(', ')}`)
  return found as HTMLButtonElement
}

describe('ConversationView (view-level mount)', () => {
  it('loads sessions for the decoded operator and opens one to show its messages', async () => {
    vi.mocked(conversationApi.listSessions).mockResolvedValue([
      session({
        messages: [
          msg({ id: 'm-u', role: 'user', content: '查询 run-1000' }),
          msg({ id: 'm-a', content: '当前状态：已完成' }),
        ],
      }),
    ])

    mounted = mount(ConversationView, {}, undefined, installApp)
    await flush()

    expect(conversationApi.listSessions).toHaveBeenCalledWith('operator')
    const sessions = mounted.container.querySelectorAll('.session')
    expect(sessions).toHaveLength(1)
    expect(sessions[0]?.textContent).toContain('sess-111…')
    expect(sessions[0]?.textContent).toContain('已完成')
    expect(sessions[0]?.textContent).toContain('2 条消息')

    ;(sessions[0] as HTMLElement).click()
    await flush()

    const msgs = mounted.container.querySelectorAll('.msg')
    expect(msgs).toHaveLength(2)
    expect(msgs[0]?.textContent).toContain('查询 run-1000')
    expect(msgs[1]?.textContent).toContain('当前状态：已完成')
    expect(mounted.container.querySelector('.chat .lv-panel__title')?.textContent).toContain('会话 sess-111…')
    // 未选择 state is replaced by the conversation.
    expect(mounted.container.textContent).not.toContain('未选择会话')
  })

  it('shows the promote button only in reviewing and turns the reply into a change link', async () => {
    const reviewing = session({
      id: 'sess-aaaa1111',
      state: 'reviewing',
      messages: [
        msg({
          id: 'm-rec',
          content: '建议执行 ALTER TABLE ...',
          action: { type: 'none', payload: { recommendation_id: 'rec-7' } },
        }),
      ],
    })
    const promoted = session({
      id: 'sess-aaaa1111',
      state: 'done',
      messages: [
        msg({
          id: 'm-rec',
          content: '建议执行 ALTER TABLE ...',
          action: { type: 'none', payload: { recommendation_id: 'rec-7' } },
        }),
        msg({
          id: 'm-done',
          content: '已创建草稿变更 chg-42',
          action: { type: 'none', payload: { change_id: 'chg-42' } },
        }),
      ],
    })
    vi.mocked(conversationApi.listSessions).mockResolvedValue([reviewing])
    vi.mocked(conversationApi.sendMessage).mockResolvedValue({
      text: '已创建草稿变更 chg-42',
      action_type: 'none',
      action_payload: { change_id: 'chg-42' },
      session_id: 'sess-aaaa1111',
    })
    vi.mocked(conversationApi.getSession).mockResolvedValue(promoted)

    mounted = mount(ConversationView, {}, undefined, installApp)
    await flush()
    ;(mounted.container.querySelector('.session') as HTMLElement).click()
    await flush()

    const promote = mounted.container.querySelector('[data-testid="promote-recommendation"]') as HTMLButtonElement
    expect(promote).toBeTruthy()
    expect(promote.textContent).toContain('一键生成变更并提交审批')

    // After the first send the refreshed list reflects the promoted state, so
    // the button disappears and the change link takes its place.
    vi.mocked(conversationApi.listSessions).mockResolvedValue([promoted])
    promote.click()
    await flush()
    await flush()

    expect(conversationApi.sendMessage).toHaveBeenCalledWith('sess-aaaa1111', 'operator', '执行')
    expect(conversationApi.getSession).toHaveBeenCalledWith('sess-aaaa1111', 'operator')
    expect(mounted.container.querySelector('[data-testid="promote-recommendation"]')).toBeNull()
    const link = mounted.container.querySelector('[data-testid="promoted-change-link"]') as HTMLAnchorElement
    expect(link).toBeTruthy()
    expect(link.getAttribute('href')).toBe('/changes/chg-42')
    expect(link.textContent).toContain('查看变更 chg-42')
  })

  it('renders the error tier when the session list fails and retries into the list', async () => {
    vi.mocked(conversationApi.listSessions)
      .mockRejectedValueOnce({ code: 500, message: 'sessions backend down' })
      .mockResolvedValueOnce([session()])

    mounted = mount(ConversationView, {}, undefined, installApp)
    await flush()

    expect(mounted.container.querySelector('.state--error')).toBeTruthy()
    expect(mounted.container.querySelector('.state__message')?.textContent).toBe('sessions backend down')
    expect(mounted.container.querySelector('.chat-layout')).toBeNull()

    buttonByText(mounted.container, '重试').click()
    await flush()

    expect(conversationApi.listSessions).toHaveBeenCalledTimes(2)
    expect(mounted.container.querySelector('.state--error')).toBeNull()
    expect(mounted.container.querySelectorAll('.session')).toHaveLength(1)
  })

  it('creates a session from the empty state and opens it', async () => {
    vi.mocked(conversationApi.listSessions).mockResolvedValue([])
    vi.mocked(conversationApi.newSession).mockResolvedValue(session({ id: 'sess-new00001', state: 'idle' }))

    mounted = mount(ConversationView, {}, undefined, installApp)
    await flush()
    expect(mounted.container.textContent).toContain('暂无会话')

    buttonByText(mounted.container, '新建').click()
    await flush()

    expect(conversationApi.newSession).toHaveBeenCalledWith('operator')
    const sessions = mounted.container.querySelectorAll('.session')
    expect(sessions).toHaveLength(1)
    expect(sessions[0]?.textContent).toContain('sess-new…')
    // openSession() selected it: the empty-selection block is gone and the
    // composer is available.
    expect(mounted.container.textContent).not.toContain('未选择会话')
    expect(mounted.container.querySelector('.composer')).toBeTruthy()
  })
})
