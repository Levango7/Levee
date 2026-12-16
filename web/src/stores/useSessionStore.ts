// Session store: the single home for the operator's bearer-token semantics.
//
// The persistence rules live in module-level pure functions
// (readStoredToken/writeStoredToken/clearStoredToken) rather than inside the
// store body, and BOTH consumers delegate to them:
//
//   - the session store (components, P2/P3 slices) wraps them in a setup
//     store, adding an isAuthenticated getter over the same semantics;
//   - api/client.ts (and through it the SSE streams and login views) calls
//     the pure functions directly.
//
// Why client.ts must not go through useSessionStore(): the api client is
// imported before the app mounts (no active pinia yet) and, in tests,
// freshClient() rebuilds the module graph with vi.resetModules(), which also
// resets the pinia module itself — an active pinia set in vitest.setup.ts
// then belongs to a dead module instance. Pure functions have no such
// lifecycle: one code path, pinia or not.
//
// Why the token stays a read-through of localStorage instead of a cached
// ref: the storage is the source of truth (a second tab, a hard reload or
// the 401 handler may change it outside this store), and the existing
// client.spec.ts baseline clears localStorage directly in beforeEach — a
// cached ref would desynchronize and change observable behaviour. A reactive
// ref over a storage-event listener is the follow-up when a component
// actually needs live auth state.
const TOKEN_KEY = 'levee.token'

/** The bearer token, read through to localStorage on every call. */
export function readStoredToken(): string {
  return localStorage.getItem(TOKEN_KEY) ?? ''
}

/**
 * Store a token. An empty string clears it — the storage level never holds
 * `''`, because `getItem` returning `''` and `null` must mean the same thing
 * to every reader (no session).
 */
export function writeStoredToken(next: string): void {
  if (next) {
    localStorage.setItem(TOKEN_KEY, next)
  } else {
    localStorage.removeItem(TOKEN_KEY)
  }
}

/** Drop the token. Explicit counterpart to writeStoredToken for logout flows. */
export function clearStoredToken(): void {
  localStorage.removeItem(TOKEN_KEY)
}

import { computed } from 'vue'
import { defineStore } from 'pinia'

export const useSessionStore = defineStore('session', () => {
  /** The bearer token, read through to localStorage on every access. */
  const token = computed(() => readStoredToken())

  /** True when a token is present. Evaluated on access, not watched. */
  const isAuthenticated = computed(() => token.value !== '')

  return {
    token,
    isAuthenticated,
    /** Store a token; empty string clears. See writeStoredToken. */
    signIn: writeStoredToken,
    /** Drop the token. See clearStoredToken. */
    signOut: clearStoredToken,
  }
})
