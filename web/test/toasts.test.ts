import { expect, it, vi } from 'vitest'
import { notify, notifyError, toasts } from '../src/ui.ts'

it('keeps an error until it is dismissed, and the newest four of the others', () => {
  vi.useFakeTimers()
  notifyError(new Error('it broke'))
  for (let i = 1; i <= 6; i++) notify(`${i}`)
  expect(toasts.value.map((t) => t.text)).toEqual(['it broke', '3', '4', '5', '6'])
})
