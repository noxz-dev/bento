import { effectScope, nextTick, ref } from 'vue'
import { expect, test, vi } from 'vitest'
import { useResource } from '../src/ui.ts'

vi.stubGlobal('document', { hidden: false, addEventListener() {}, removeEventListener() {} })

function setup(key = ref('a')) {
  const answers: ((v: string) => void)[] = []
  const scope = effectScope()
  const res = scope.run(() => useResource(() => new Promise<string>((ok) => answers.push(ok)), { key: () => key.value }))!
  const answer = async (i: number, v: string) => { answers[i]!(v); await nextTick(); await nextTick() }
  return { res, key, scope, answer }
}

test('an answer is shown although a newer request is already running', async () => {
  const { res, answer } = setup()
  void res.refresh()
  await answer(0, 'first')
  expect(res.data.value).toBe('first')
  await answer(1, 'second')
  expect(res.data.value).toBe('second')
})

test('a late answer never replaces a newer one', async () => {
  const { res, answer } = setup()
  void res.refresh()
  await answer(1, 'new')
  await answer(0, 'old')
  expect(res.data.value).toBe('new')
})

test('an answer for the previous key is dropped', async () => {
  const { res, key, answer } = setup()
  key.value = 'b'
  await nextTick()
  await answer(0, 'of a')
  expect(res.data.value).toBeUndefined()
  await answer(1, 'of b')
  expect(res.data.value).toBe('of b')
})
