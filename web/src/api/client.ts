// HTTP API client wrapping axios. All LEVEE frontend calls go through this
// module so that authentication, error normalisation and the /api prefix live
// in one place. The backend is grpc-gateway: every gRPC method is exposed as a
// REST verb under /api/v1/<service>/<method>.
import axios, { AxiosError, AxiosInstance, AxiosRequestConfig, AxiosResponse } from 'axios'

import type { ApiError } from '@/types/levee'
import { clearStoredToken, readStoredToken, writeStoredToken } from '@/stores/useSessionStore'

const BASE_URL = '/api/v1'

// Token storage helpers. Since P1 the token semantics live in
// src/stores/useSessionStore.ts: the key is namespaced there and the storage
// remains the source of truth so a page refresh preserves the session. These
// wrappers keep their historical signatures — six call sites (sso, identity,
// useSSEStream, login views, App) import them by name — while delegating to
// the store module's pure functions, so there is exactly one place that
// defines what a session is. The pure functions are used directly, not
// useSessionStore(): this module is imported before the app mounts (no active
// pinia yet), and tests rebuild the module graph with vi.resetModules(),
// which resets the pinia module itself — see the store file for the full
// lifecycle argument.

export function getToken(): string {
  return readStoredToken()
}

export function setToken(token: string): void {
  writeStoredToken(token)
}

// Explicit counterpart to setToken for logout / login-page "clear" actions.
export function clearToken(): void {
  clearStoredToken()
}

// Singleton axios instance. Created once and reused; exporting the instance
// itself would also work, but the per-verb helpers below give us a single
// place to map AxiosError -> ApiError.
const client: AxiosInstance = axios.create({
  baseURL: BASE_URL,
  timeout: 30_000,
  headers: {
    'Content-Type': 'application/json',
  },
})

// Request interceptor: attach the bearer token if present.
client.interceptors.request.use(
  (config) => {
    const token = getToken()
    if (token) {
      config.headers = config.headers ?? {}
      config.headers.Authorization = `Bearer ${token}`
    }
    return config
  },
  (error) => Promise.reject(error),
)

// Guards against concurrent 401s triggering multiple redirects. Once we start
// navigating to /login, every other in-flight 401 can safely be ignored.
let redirectingToLogin = false

// Paths where a 401 must not trigger a redirect (the login flow itself).
const LOGIN_PATHS = new Set(['/login', '/login/callback'])

/**
 * The console's 401 policy, in one place.
 *
 * A 401 means the session ended: drop the token and send the operator to the
 * login page, exactly once (a second concurrent 401 must not fight the first
 * navigation). The REST client calls it from the axios response interceptor;
 * the live streams call it from their own loop, because fetch() bypasses
 * axios entirely — two callers, one policy.
 */
export function handleUnauthorizedResponse(): void {
  clearToken()
  const path = window.location.pathname
  if (redirectingToLogin || LOGIN_PATHS.has(path)) {
    return
  }
  redirectingToLogin = true
  window.location.href = '/login'
}

// Response interceptor: unwrap errors into a stable ApiError shape so callers
// do not have to deal with AxiosError internals.
client.interceptors.response.use(
  (response) => response,
  (error: AxiosError) => {
    if (error.response?.status === 401) {
      handleUnauthorizedResponse()
    }
    return Promise.reject(normalizeError(error))
  },
)

function normalizeError(error: AxiosError): ApiError {
  if (error.response) {
    // A 401 always means the session expired; show a consistent message
    // instead of leaking the raw backend error to the page.
    if (error.response.status === 401) {
      return {
        code: 401,
        message: '登录已过期，请重新登录',
        details: error.response.data,
      }
    }
    // The backend (grpc-gateway + our handlers) returns {"error": "..."} on
    // failure; older shapes used {message}. Prefer error, then message, then
    // the axios-generated message.
    const data = error.response.data as
      | { error?: string; message?: string; code?: number }
      | undefined
    return {
      code: error.response.status,
      message: data?.error || data?.message || error.message || `HTTP ${error.response.status}`,
      details: data,
    }
  }
  if (error.request) {
    return {
      code: 0,
      message: '网络异常：服务器未响应',
    }
  }
  return {
    code: -1,
    message: error.message || '未知错误',
  }
}

// Generic request helpers. They return the response `data` directly so callers
// can write `const change = await get<Change>('/changes/123')`.
export async function get<T>(url: string, config?: AxiosRequestConfig): Promise<T> {
  const res: AxiosResponse<T> = await client.get<T>(url, config)
  return res.data
}

export async function post<T>(url: string, body?: unknown, config?: AxiosRequestConfig): Promise<T> {
  const res: AxiosResponse<T> = await client.post<T>(url, body, config)
  return res.data
}

export async function put<T>(url: string, body?: unknown, config?: AxiosRequestConfig): Promise<T> {
  const res: AxiosResponse<T> = await client.put<T>(url, body, config)
  return res.data
}

export async function del<T>(url: string, config?: AxiosRequestConfig): Promise<T> {
  const res: AxiosResponse<T> = await client.delete<T>(url, config)
  return res.data
}

// getText fetches a response body as text.
//
// The one caller is the DB Change Ticket export: the same endpoint serves
// protojson by default and a Markdown document with ?format=markdown. axios
// would try to JSON.parse a text body, so the response transform is disabled
// and responseType is pinned to text — the document must arrive as the exact
// bytes the server rendered, not as a re-serialised object.
export async function getText(url: string, config?: AxiosRequestConfig): Promise<string> {
  const res = await client.get<string>(url, {
    ...config,
    responseType: 'text',
    transformResponse: [(data: unknown) => data],
  })
  return typeof res.data === 'string' ? res.data : String(res.data)
}

// Re-export the raw instance for advanced use cases (e.g. cancel tokens).
export { client as axiosClient }