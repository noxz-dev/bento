import { describe, expect, it } from 'vitest'
import type { Role, State, Status } from '../src/api.ts'
import { blocked, httpUrl, nextSteps, readOnly, type EnvAction } from '../src/access.ts'
import { build, catalog, people } from '../mock/data.ts'

const { anna, jonas, admin } = people
const at = (role: Role, state: State = 'ready') => ({ name: 'shop', role, state })
const all: EnvAction[] = ['start', 'stop', 'redeploy', 'run-job', 'change', 'refresh', 'rollback', 'save-data', 'move', 'reset-data', 'extend', 'destroy']
const allowed = (role: Role, state: State) => all.filter((a) => !blocked(a, at(role, state)))

describe('blocked', () => {
  it('lets readers do nothing', () => {
    expect(allowed('reader', 'ready')).toEqual([])
    expect(allowed('reader', 'stopped')).toEqual([])
  })
  it('lets people do everything the state allows', () => {
    expect(allowed('editor', 'ready')).toEqual(all.filter((a) => a !== 'start'))
    expect(allowed('editor', 'failed')).not.toContain('run-job')
    expect(allowed('editor', 'failed')).toContain('reset-data')
  })
  it('leaves main without branches, also for admins', () => {
    expect(all.filter((a) => blocked(a, { ...at('editor'), name: 'main' }))).toEqual(['start', 'change'])
  })
  it('allows nothing on an environment that is going away', () => {
    expect(allowed('editor', 'destroying')).toEqual([])
    expect(blocked('destroy', at('editor', 'destroying'))).toBe('This environment is being destroyed.')
  })
})

const env = (over: Partial<Status> = {}): Status => ({
  ...build({
    id: 'aaaaaa', name: 'x', state: 'failed', creator: anna, age: 1, revision: 2, applied: 1,
    members: [
      { repo: 'web', number: 5, title: '', branch: 'b', head: 'c', author: jonas, joined_by: 'tag', state: 'open', url: 'https://git.example/web/5' },
      { repo: 'database', number: 9, title: '', branch: 'b', head: 'c', author: anna, joined_by: 'tag', state: 'open', url: 'https://git.example/db/9' },
    ],
    problem: { reason: 'job_exit_nonzero', message: 'm', component: 'migrator' },
  }),
  role: 'editor', ...over,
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
    const [step] = nextSteps(env({ role: 'reader', next_actions: ['reset-data'] }), jonas, catalog)
    expect(step).toMatchObject({ kind: 'do', blocked: readOnly })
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
