import { existsSync, readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'

import { describe, expect, it } from 'vitest'

// Structural pin for the conversation recommendation bridge, not a render test
// (this repo has no @vue/test-utils). The backend bridge has existed since
// 2026-09-26 (internal/conversation/change_bridge.go): replying "执行" in the
// reviewing state creates a draft Change and moves the session to done. The
// view only printed the raw action type, so the console offered no affordance
// for that loop. What has to stay true, asserted against the view source:
//   - the button is gated on the session's `reviewing` state AND on an action
//     payload carrying a recommendation_id without a change_id — a finished
//     promotion (payload carries change_id) must render a link, not a second
//     button; a message from an already-terminal session must offer nothing;
//   - the button sends the same word ("执行") the operator could type, through
//     the same sendMessage endpoint — it is not a second create path;
//   - the promoted change is a router link to the change detail route.
function locate(rel: string): string {
	let dir = process.cwd()
	for (let hop = 0; hop < 4; hop++) {
		for (const candidate of [rel, join('web', rel)]) {
			const p = join(dir, candidate)
			if (existsSync(p)) return readFileSync(p, 'utf8')
		}
		const parent = dirname(dir)
		if (parent === dir) break
		dir = parent
	}
	throw new Error(`cannot locate ${rel} from ${process.cwd()}`)
}

const view = locate('src/views/ConversationView.vue')

describe('conversation recommendation bridge', () => {
	it('offers the promote button only while a recommendation awaits confirmation', () => {
		expect(view).toContain("activeSessionState() !== 'reviewing'")
		expect(view).toContain('payload?.recommendation_id && !payload?.change_id')
		expect(view).toContain('data-testid="promote-recommendation"')
	})

	it('sends the confirm word through the existing message endpoint', () => {
		expect(view).toContain("sendText('执行')")
		expect(view).toContain('conversationApi.sendMessage(activeSessionID.value, currentUserID.value, text)')
		expect(view).toContain('await sendText(text)')
	})

	it('renders the promoted change as a link rather than a second button', () => {
		expect(view).toContain('data-testid="promoted-change-link"')
		expect(view).toContain(':to="`/changes/${changeIDOf(m)}`"')
	})
})
