import { describe, expect, it } from 'vitest'
import type { CatalogView, Identity, Role, State, Status } from '../src/api.ts'
import { blocked, httpUrl, mayOverride, nextSteps, type EnvAction } from '../src/access.ts'
import { build, catalog, people } from '../mock/data.ts'

const { anna, jonas, admin, bot } = people
const at = (role: Role, state: State = 'ready') => ({ role, state })
const all: EnvAction[] = ['start', 'stop', 'redeploy', 'run-job', 'change', 'modes', 'policy', 'refresh', 'rollback', 'reset-data', 'extend', 'owners', 'destroy']
const allowed = (role: Role, state: State, who: Identity = anna) => all.filter((a) => !blocked(a, at(role, state), who))

describe('blocked', () => {
  it('lets readers do nothing', () => {
    expect(allowed('reader', 'ready')).toEqual([])
    expect(allowed('reader', 'stopped')).toEqual([])
  })
  it('lets members work on it but not decide about it', () => {
    expect(allowed('member', 'ready')).toEqual(['stop', 'redeploy', 'run-job', 'change'])
    expect(allowed('member', 'stopped')).toEqual(['start', 'change'])
  })
  it('lets owners do everything the state allows', () => {
    expect(allowed('owner', 'ready')).toEqual(all.filter((a) => a !== 'start'))
    expect(allowed('owner', 'failed')).not.toContain('run-job')
    expect(allowed('owner', 'failed')).toContain('reset-data')
  })
  it('allows nothing on an environment that is going away', () => {
    expect(allowed('owner', 'destroying')).toEqual([])
    expect(blocked('destroy', at('owner', 'destroying'), anna)).toBe('This environment is being destroyed.')
  })
  it('keeps agents from naming owners of their own environments', () => {
    expect(allowed('owner', 'ready', bot)).not.toContain('owners')
    expect(allowed('owner', 'ready', bot)).toContain('destroy')
  })
})

const env = (over: Partial<Status> = {}): Status => ({
  ...build({
    id: 'aaaaaa', name: 'x', state: 'failed', owner: anna, age: 1, revision: 2, applied: 1,
    members: [
      { repo: 'web', number: 5, title: '', branch: 'b', head: 'c', author: jonas, joined_by: 'tag', state: 'open', url: 'https://git.example/web/5' },
      { repo: 'database', number: 9, title: '', branch: 'b', head: 'c', author: anna, joined_by: 'tag', state: 'open', url: 'https://git.example/db/9' },
    ],
    problem: { reason: 'job_exit_nonzero', message: 'm', component: 'migrator' },
  }),
  role: 'owner', ...over,
})

describe('mayOverride', () => {
  it('limits members to the repositories of their own pull requests', () => {
    const e = env({ role: 'member' })
    expect(mayOverride('admin', e, jonas, catalog)).toBe(true) // same repository as web
    expect(mayOverride('api', e, jonas, catalog)).toBe(false)
    expect(mayOverride('api', env(), jonas, catalog)).toBe(true)
  })
  it('lets members change an override they made themselves', () => {
    const e = env({ role: 'member' })
    e.components.api!.source = `user:${jonas.id}`
    expect(mayOverride('api', e, jonas, undefined as CatalogView | undefined)).toBe(true)
  })
})

describe('nextSteps', () => {
  it('leads to the log and the pull request of the component that failed', () => {
    const steps = nextSteps(env({ next_actions: ['read-logs', 'push-fix', 'reset-data'] }), anna, catalog)
    expect(steps).toEqual([
      { kind: 'logs', component: 'migrator', label: 'Read the migrator log' },
      { kind: 'link', href: 'https://git.example/db/9', label: 'Open pull request database #9' },
      { kind: 'do', action: 'reset-data', label: 'Reset data', blocked: undefined },
    ])
  })
  it('explains a step the caller may not take', () => {
    const [step] = nextSteps(env({ role: 'member', next_actions: ['reset-data'] }), jonas, catalog)
    expect(step).toMatchObject({ kind: 'do', blocked: 'Only an owner can do this.' })
  })
  it('does not send an admin to an admin, or repeat one pull request', () => {
    expect(nextSteps(env({ next_actions: ['ask-admin'] }), admin, catalog)).toEqual([])
    expect(nextSteps(env({ next_actions: ['push-fix', 'update-branch'] }), anna, catalog)).toHaveLength(1)
  })
})

it('turns only web addresses into links', () => {
  expect(httpUrl('https://x.example')).toBe('https://x.example')
  expect(httpUrl('javascript:alert(1)')).toBeUndefined()
  expect(httpUrl(undefined)).toBeUndefined()
})
