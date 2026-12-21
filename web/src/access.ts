// What the caller may do with an environment, and why not. The server decides;
// this keeps the dashboard from offering what it would refuse.
import type { CatalogView, Identity, Member, NextAction, Status, Summary } from './api.ts'

export type EnvAction =
  | 'start' | 'stop' | 'redeploy' | 'run-job' | 'change' | 'modes' | 'policy' | 'refresh'
  | 'rollback' | 'reset-data' | 'extend' | 'owners' | 'destroy'

/** undefined when allowed, otherwise the reason in words. */
export type Blocked = string | undefined

const memberActions: EnvAction[] = ['start', 'stop', 'redeploy', 'run-job', 'change']

const inProgress = new Set(['requested', 'resolving', 'provisioning', 'migrating', 'starting'])

export function blocked(action: EnvAction, env: Pick<Summary, 'role' | 'state'>, who: Identity): Blocked {
  if (env.state === 'destroying') return 'This environment is being destroyed.'
  if (env.state === 'destroyed') return 'This environment is destroyed.'
  if (action === 'owners' && who.kind === 'agent') return 'Agents cannot name owners.'
  if (env.role === 'reader') {
    return memberActions.includes(action)
      ? 'Only owners and members can do this.'
      : 'Only an owner can do this.'
  }
  if (env.role === 'member' && !memberActions.includes(action)) return 'Only an owner can do this.'
  switch (action) {
    case 'start':
      return env.state === 'stopped' ? undefined : 'It is not stopped.'
    case 'stop':
      return env.state === 'stopped' ? 'It is already stopped.' : undefined
    case 'run-job':
      if (env.state === 'ready' || env.state === 'degraded') return undefined
      return env.state === 'stopped' ? 'Start the environment first.' : 'Jobs run once the environment is ready.'
    case 'redeploy':
      return env.state === 'stopped' ? 'Start the environment first.' : undefined
  }
  return undefined
}

export const isInProgress = (state: string) => inProgress.has(state)

/** Members change only the components their own pull requests or overrides cover. */
export function mayOverride(
  component: string, env: Pick<Status, 'role' | 'members' | 'components'>, who: Identity, catalog?: CatalogView,
): boolean {
  if (env.role === 'owner') return true
  if (env.role === 'reader') return false
  if (env.components[component]?.source === `${who.kind}:${who.id}`) return true
  const repo = catalog?.components[component]?.repository
  return env.members.some((m) => m.repo === repo && m.author.kind === who.kind && m.author.id === who.id)
}

export function adminOnly(who: Identity): Blocked {
  return who.admin && who.kind !== 'agent' ? undefined : 'Only an admin can do this.'
}

export const canOwn = (owner: Identity, who: Identity) =>
  (owner.kind === who.kind && owner.id === who.id) || (owner.kind === 'agent' && owner.responsible === who.id)

export type NextStep =
  | { kind: 'do'; action: 'redeploy' | 'reset-data'; label: string; blocked: Blocked }
  | { kind: 'logs'; component: string; label: string }
  | { kind: 'link'; href: string; label: string }
  | { kind: 'mine'; label: string }
  | { kind: 'note'; text: string }

/** Turns the suggested actions of a problem into something to press, or to know. */
export function nextSteps(env: Status, who: Identity, catalog?: CatalogView): NextStep[] {
  const component = env.problem?.component
  const repo = component && catalog?.components[component]?.repository
  const pulls = env.members.filter((m) => httpUrl(m.url))
  const fix = pulls.filter((m) => m.repo === repo)
  const steps = env.next_actions.flatMap((a) => toStep(a))
  // Two suggestions can lead to the same pull request.
  return steps.filter((s, i) => i === steps.findIndex((o) => JSON.stringify(o) === JSON.stringify(s)))

  function open(list: Member[]): NextStep[] {
    return list.map((m) => ({ kind: 'link', href: m.url!, label: `Open pull request ${m.repo} #${m.number}` }))
  }
  function toStep(a: NextAction): NextStep[] {
    switch (a) {
      case 'redeploy':
        return [{ kind: 'do', action: 'redeploy', label: 'Redeploy', blocked: blocked('redeploy', env, who) }]
      case 'reset-data':
        return [{ kind: 'do', action: 'reset-data', label: 'Reset data', blocked: blocked('reset-data', env, who) }]
      case 'read-logs':
        return component ? [{ kind: 'logs', component, label: `Read the ${component} log` }] : []
      case 'push-fix':
      case 'update-branch':
        return fix.length ? open(fix) : [{ kind: 'note', text: 'A new commit on the branch resumes the change.' }]
      case 'fix-tag':
        return open(pulls)
      case 'destroy-other':
        return [{ kind: 'mine', label: 'Show my environments' }]
      case 'ask-admin':
        return who.admin ? [] : [{ kind: 'note', text: 'An admin can look into this.' }]
      case 'wait':
        return [{ kind: 'note', text: 'Bento continues by itself. There is nothing to do.' }]
      default:
        return []
    }
  }
}

/** Links come from the Git host and from descriptors; only web addresses become one. */
export function httpUrl(url: string | undefined): string | undefined {
  return url && /^https?:\/\//i.test(url) ? url : undefined
}
