import type { LogInstance, LogLine, LogPage } from './api.ts'

export type LogRow = LogLine & { instance: string }
export interface LogView { rows: LogRow[]; instance?: LogInstance; dropped: boolean }

export const emptyLog: LogView = { rows: [], dropped: false }
const keep = 5000

/**
 * Adds a page to what is shown. A follow-up read asks for everything since the
 * newest line, so lines of that instant come again and must not be doubled.
 */
export function appendPage(view: LogView, page: LogPage): LogView {
  const id = page.instance?.id ?? ''
  const sameInstance = view.instance?.id === id
  const last = view.rows.at(-1)
  const shown = new Map<string, number>()
  if (sameInstance && last) {
    for (let i = view.rows.length - 1; i >= 0 && view.rows[i]!.at === last.at; i--) {
      const k = view.rows[i]!.stream + view.rows[i]!.text
      shown.set(k, (shown.get(k) ?? 0) + 1)
    }
  }
  const fresh = page.lines.filter((l) => {
    if (!sameInstance || !last) return true
    const order = Date.parse(l.at) - Date.parse(last.at)
    if (order < 0) return false
    if (l.at !== last.at) return true
    const k = l.stream + l.text
    const n = shown.get(k) ?? 0
    if (n) shown.set(k, n - 1)
    return !n
  })
  if (sameInstance && !fresh.length) return view
  const rows = view.rows.concat(fresh.map((l) => ({ ...l, instance: id })))
  return {
    instance: page.instance,
    rows: rows.slice(-keep),
    dropped: view.dropped || page.truncated || rows.length > keep,
  }
}

export function matches(row: LogRow, text: string, stream: '' | 'stderr'): boolean {
  return (!stream || row.stream === stream) && (!text || row.text.toLowerCase().includes(text.toLowerCase()))
}
