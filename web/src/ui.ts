import {
  computed, nextTick, onScopeDispose, readonly, ref, shallowRef, watch, type Component, type Ref, type ShallowRef,
} from 'vue'
import { ApiError } from './api.ts'
import { sentence } from './format.ts'
import { signedOut } from './session.ts'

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
  let shown = 0 // answers up to this run are out of date
  let timer: ReturnType<typeof setTimeout> | undefined

  async function refresh() {
    const mine = ++run
    clearTimeout(timer)
    loading.value = true
    try {
      const result = await read()
      if (mine <= shown) return
      shown = mine
      data.value = result
      error.value = undefined
      at.value = Date.now()
    } catch (e) {
      if (mine !== run || mine <= shown) return
      error.value = asApiError(e)
    }
    if (mine !== run) return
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
    shown = ++run
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onShow)
  })
  watch(opts.key ?? (() => 0), () => {
    shown = run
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

/** Copies a text and says so for a moment. `otherwise` is what to do where the browser does not allow it. */
export function useCopy(otherwise = 'Select the text to copy it') {
  const said = ref('')
  let timer: ReturnType<typeof setTimeout> | undefined
  onScopeDispose(() => clearTimeout(timer))
  async function copy(text: string): Promise<boolean> {
    const done = await navigator.clipboard.writeText(text).then(() => true, () => false)
    said.value = done ? 'Copied' : otherwise
    clearTimeout(timer)
    timer = setTimeout(() => { said.value = '' }, done ? 2000 : 6000)
    return done
  }
  return { said: readonly(said), copied: computed(() => said.value === 'Copied'), copy }
}

const clock = ref(Date.now())
setInterval(() => { if (!document.hidden) clock.value = Date.now() }, 1000)
/** The current time, for ages that move by themselves. */
export const now = readonly(clock)

export interface Toast { id: number; kind: 'ok' | 'bad'; text: string; hint?: string }
export const toasts = ref<Toast[]>([])
let nextToast = 1

export function dismiss(id: number) { toasts.value = toasts.value.filter((t) => t.id !== id) }
export function notify(text: string) {
  const id = nextToast++
  const crowded = toasts.value.filter((t) => t.kind === 'ok').slice(0, -3)
  toasts.value = [...toasts.value.filter((t) => !crowded.includes(t)), { id, kind: 'ok', text }]
  setTimeout(() => dismiss(id), 6000)
}
/** Errors stay until dismissed. */
export function notifyError(e: unknown) {
  const err = asApiError(e)
  toasts.value = [...toasts.value, { id: nextToast++, kind: 'bad', text: sentence(err.message), hint: err.hint }]
}

export const dialog = shallowRef<{ component: Component; props: Record<string, unknown> }>()
export function openDialog(component: Component, props: Record<string, unknown> = {}) {
  dialog.value = { component, props }
}
export function closeDialog() { dialog.value = undefined }
/** Moves the focus to the first field that was filled in wrong, once it is marked. */
export function focusMistake() { void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus()) }
