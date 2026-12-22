import type { Identity, Policy, PolicyPatch, Quota } from './api.ts'
import { goDuration } from './format.ts'

/** What an environment gets when a request says nothing about it. */
export const defaultPolicy = (who: Identity, quota: Quota): Policy => ({
  auto_update: true,
  idle_stop_after: quota.idle_stop ?? '4h0m0s',
  on_schema_conflict: who.kind === 'agent' ? 'reset' : 'ask',
  seed: 'none',
})

/** Only what differs, or undefined when nothing does. */
export function policyPatch(from: Policy, to: Policy): PolicyPatch | undefined {
  const patch: PolicyPatch = {
    ...(to.auto_update !== from.auto_update && { auto_update: to.auto_update }),
    ...(goDuration(to.idle_stop_after) !== goDuration(from.idle_stop_after) && { idle_stop_after: to.idle_stop_after }),
    ...(to.on_schema_conflict !== from.on_schema_conflict && { on_schema_conflict: to.on_schema_conflict }),
    ...((to.seed || 'none') !== (from.seed || 'none') && { seed: to.seed || 'none' }),
  }
  return Object.keys(patch).length ? patch : undefined
}
