import { expect, it } from 'vitest'
import { defaultPolicy, policyPatch } from '../src/policy.ts'

const base = defaultPolicy({ kind: 'user', id: 'a' }, { idle_stop: '4h0m0s' })

it('sends only what was changed', () => {
  expect(policyPatch(base, { ...base })).toBeUndefined()
  expect(policyPatch(base, { ...base, idle_stop_after: '4h' })).toBeUndefined()
  expect(policyPatch(base, { ...base, idle_stop_after: '0h' })).toEqual({ idle_stop_after: '0h' })
  expect(policyPatch(base, { ...base, auto_update: false, seed: 'demo' })).toEqual({ auto_update: false, seed: 'demo' })
})
it('treats an empty seed as none', () => {
  expect(policyPatch(base, { ...base, seed: '' })).toBeUndefined()
  expect(policyPatch({ ...base, seed: 'demo' }, { ...base, seed: '' })).toEqual({ seed: 'none' })
})
