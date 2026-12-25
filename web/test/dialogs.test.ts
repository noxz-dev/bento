import { expect, it } from 'vitest'
import { later, open, refuse, serve, settle } from './page.ts'
import { build, catalog, people } from '../mock/data.ts'
import { loadMe } from '../src/session.ts'
import type { ChangeResult } from '../src/api.ts'
import ChangeDialog from '../src/components/ChangeDialog.vue'
import CreateDialog from '../src/components/CreateDialog.vue'
import EgressDialog from '../src/components/EgressDialog.vue'
import ExtendDialog from '../src/components/ExtendDialog.vue'
import ModeRows from '../src/components/ModeRows.vue'
import TokenDialog from '../src/components/TokenDialog.vue'

const { admin, anna } = people
const env = build({ id: 'aaaaaa', name: 'shop', state: 'ready', creator: anna, age: 1, revision: 1 })
const result: Partial<ChangeResult> = { name: 'shop', changed: true, plan: { actions: [], recreates: [], destructive: false, memory_bytes: 0, notes: [], problems: [] } }
const me = { identity: admin, quota: { lifetime: '72h0m0s', max_lifetime: '336h0m0s', idle_stop: '4h0m0s' } }

async function creating(answers: Record<string, unknown>) {
  const asked = serve({ '/me': me, '/catalog': catalog, '/saved-data': [], ...answers })
  await loadMe()
  const s = await open(CreateDialog)
  s.rows[0].what = 'repo:api'
  s.rows[0].ref = 'feature/x'
  await settle()
  return { s, asked }
}

it('shows no plan of a form that changed while the plan was made', async () => {
  let plan = later()
  serve({ '/environments/shop': () => plan.given })
  const change = await open(ChangeDialog, { env, catalog })
  change.preview()
  await settle()
  change.modes = { postgres: 'dedicated' }
  await plan.answer(result)
  expect(change.plan).toBeUndefined()

  plan = later()
  const { s: create } = await creating({ '/environments': () => plan.given })
  create.preview()
  await settle()
  create.modes = { postgres: 'dedicated' }
  await plan.answer(result)
  expect(create.plan).toBeUndefined()
  create.preview()
  await settle()
  expect(create.plan).toBeDefined()
})

it('offers to join only the environment whose name was refused', async () => {
  const { s } = await creating({ '/environments': () => refuse('conflict') })
  s.name = 'checkout'
  await s.create()
  expect(s.taken).toBe('checkout')
  s.name = 'checkout-2'
  await settle()
  expect(s.taken).toBe('')
})

it('leaves the host of a refused call to the server', async () => {
  const asked = serve({ '/egress': {} })
  await (await open(EgressDialog, { call: { env: 'shop', host: '2001:db8::1', port: 443, count: 1, last: '' } })).save()
  const form = await open(EgressDialog)
  await form.save()
  expect(form.wrong).not.toBe('')
  form.host = '2001:db8::2'
  await form.save()
  expect(asked.map((a) => a.body.host)).toEqual(['2001:db8::1', '2001:db8::2'])
})

it('extends from now when the expiry has passed', async () => {
  serve({ '/me': me })
  await loadMe()
  const expiry = async (hours: number) => Date.parse((await open(ExtendDialog, { env: { ...env, expires_at: new Date(Date.now() + hours * 3_600_000).toISOString() } })).until_)
  const day = 24 * 3_600_000
  expect(Math.abs(await expiry(-72) - Date.now() - day)).toBeLessThan(10_000)
  expect(Math.abs(await expiry(5) - Date.now() - day - 5 * 3_600_000)).toBeLessThan(10_000)
})

it('offers a mode only where the catalog leaves a choice', async () => {
  const { clickhouse } = catalog.dependencies
  const more = { analytics: { ...clickhouse!, modes: ['dedicated' as const] }, legacy: { ...clickhouse!, modes: [] } }
  const s = await open(ModeRows, { catalog: { ...catalog, dependencies: { ...catalog.dependencies, ...more } }, modelValue: {} })
  expect(s.rows).toEqual(['auth', 'mongodb', 'postgres', 'rabbitmq'])
})

it('names the field that is missing for the chosen kind of token', async () => {
  serve({ '/me': me })
  await loadMe()
  const s = await open(TokenDialog)
  await s.create()
  expect(s.wrong).toBe('Enter the agent name, such as review-bot.')
  s.kind = 'pipeline'
  expect(s.wrong).toBe('Enter the repository, such as api.')
})
