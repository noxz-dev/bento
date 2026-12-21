import {
  onScopeDispose, readonly, ref, shallowRef, watch, type Component, type Ref, type ShallowRef,
} from 'vue'
import { ApiError } from './api.ts'
import { sentence } from './format.ts'
import { signedOut } from './session.ts'

// ---- reading ---------------------------------------------------------------

export interface Resource<T> {
  data: ShallowRef<T | undefined>
  error: ShallowRef<ApiError | undefined>
  loading: Ref<boolean>
  /** When data was read. */
  at: Ref<number>
  refresh(): Promise<void>
}

export function asApiError(e: unknown): ApiError {
  return e instanceof ApiError ? e
    : new ApiError(0, 'internal', e instanceof Error ? e.message : String(e), 'Reload the page.')
}

/**
 * Reads something and keeps the last good answer when a later read fails. Only the
 * newest read counts. `key` rereads from scratch; `every` rereads while the page is visible.
 */
export function useResource<T>(
  read: () => Promise<T>, opts: { key?: () => unknown; every?: (data: T | undefined) => number } = {},
): Resource<T> {
  const data = shallowRef<T>()
  const error = shallowRef<ApiError>()
  const loading = ref(false)
  const at = ref(0)
  let run = 0
  let timer: ReturnType<typeof setTimeout> | undefined

  async function refresh() {
    const mine = ++run
    clearTimeout(timer)
    loading.value = true
    try {
      const result = await read()
      if (mine !== run) return
      data.value = result
      error.value = undefined
      at.value = Date.now()
    } catch (e) {
      if (mine !== run) return
      error.value = asApiError(e)
    }
    loading.value = false
    schedule()
  }
  function schedule() {
    const ms = opts.every?.(data.value)
    if (ms && !signedOut.value) timer = setTimeout(() => (document.hidden ? schedule() : refresh()), ms)
  }
  const onShow = () => { if (!document.hidden && opts.every) void refresh() }
  document.addEventListener('visibilitychange', onShow)
  onScopeDispose(() => {
    run++
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onShow)
  })
  watch(opts.key ?? (() => 0), () => {
    data.value = undefined
    error.value = undefined
    void refresh()
  }, { immediate: true })
  return { data, error, loading, at, refresh }
}

/** Runs fn once after calls stop for `ms`. */
export function useDebounced(fn: () => void, ms: number): () => void {
  let timer: ReturnType<typeof setTimeout> | undefined
  onScopeDispose(() => clearTimeout(timer))
  return () => {
    clearTimeout(timer)
    timer = setTimeout(fn, ms)
  }
}

/** Runs one change at a time and keeps its error for display. */
export function useTask() {
  const busy = ref(false)
  const error = shallowRef<ApiError>()
  async function run<T>(fn: () => Promise<T>): Promise<T | undefined> {
    if (busy.value) return undefined
    busy.value = true
    error.value = undefined
    try {
      return await fn()
    } catch (e) {
      error.value = asApiError(e)
      return undefined
    } finally {
      busy.value = false
    }
  }
  return { busy, error, run }
}

const clock = ref(Date.now())
setInterval(() => { if (!document.hidden) clock.value = Date.now() }, 1000)
/** The current time, for ages that move by themselves. */
export const now = readonly(clock)

// ---- toasts ----------------------------------------------------------------

export interface Toast { id: number; kind: 'ok' | 'bad'; text: string; hint?: string }
export const toasts = ref<Toast[]>([])
let nextToast = 1

export function dismiss(id: number) { toasts.value = toasts.value.filter((t) => t.id !== id) }
export function notify(text: string) {
  const id = nextToast++
  toasts.value = [...toasts.value.slice(-3), { id, kind: 'ok', text }]
  setTimeout(() => dismiss(id), 6000)
}
/** Errors stay until dismissed. */
export function notifyError(e: unknown) {
  const err = asApiError(e)
  toasts.value = [...toasts.value.slice(-3), { id: nextToast++, kind: 'bad', text: sentence(err.message), hint: err.hint }]
}

// ---- dialogs ---------------------------------------------------------------

export const dialog = shallowRef<{ component: Component; props: Record<string, unknown> }>()
export function openDialog(component: Component, props: Record<string, unknown> = {}) {
  dialog.value = { component, props }
}
export function closeDialog() { dialog.value = undefined }

// ---- theme -----------------------------------------------------------------

export type Theme = 'system' | 'light' | 'dark'
const stored = localStorage.getItem('bento-theme')
export const theme = ref<Theme>(stored === 'light' || stored === 'dark' ? stored : 'system')

watch(theme, (t) => {
  const root = document.documentElement
  // Without this every colour transition runs at once and the switch smears.
  root.classList.add('no-transitions')
  if (t === 'system') {
    delete root.dataset.theme
    localStorage.removeItem('bento-theme')
  } else {
    root.dataset.theme = t
    localStorage.setItem('bento-theme', t)
  }
  void root.offsetHeight
  requestAnimationFrame(() => root.classList.remove('no-transitions'))
}, { immediate: true, flush: 'sync' })
