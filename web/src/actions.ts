import { api, type ChangeResult, type PullKey, type Status, type Summary } from './api.ts'
import { bytes } from './format.ts'
import { notify, notifyError, openDialog } from './ui.ts'
import { httpUrl, type EnvAction } from './access.ts'
import ExtendDialog from './components/ExtendDialog.vue'
import MoveDialog from './components/MoveDialog.vue'
import PlanDialog from './components/PlanDialog.vue'
import ResetDialog from './components/ResetDialog.vue'
import SaveDataDialog from './components/SaveDataDialog.vue'

/** A change that is shown before it is made. */
export interface Change {
  title: string
  intro?: string
  verb: string
  danger?: boolean
  /** Switches that alter the plan. */
  options?: { key: string; label: string }[]
  preview: (on: Record<string, boolean>) => Promise<ChangeResult>
  apply: (on: Record<string, boolean>) => Promise<ChangeResult>
  /** What the caller loses, beyond what the plan says. */
  lost?: () => Promise<string[]>
  done: string
  after?: () => void
}

function propose(change: Change) { openDialog(PlanDialog, { change }) }

async function direct(work: Promise<unknown>, done: string, after?: () => void) {
  try {
    await work
    notify(done)
    after?.()
  } catch (e) {
    notifyError(e)
  }
}

export async function lostWith(name: string): Promise<string[]> {
  let env: Status
  try {
    env = await api.environment(name)
  } catch {
    return [] // the plan still says what is lost
  }
  return Object.entries(env.data_bytes).map(([d, n]) => `${d} data, ${bytes(n)}`)
}

/** Takes a pull request out of its environment. */
export function takeOut(env: string, pull: PullKey, after?: () => void) {
  const name = `${pull.repo} #${pull.number}`
  propose({
    title: `Take ${name} out of ${env}?`,
    intro: 'Its components go back to main. The data stays. A tag in its title no longer counts until somebody changes it, or adds the pull request again.',
    verb: `Take out ${name}`,
    preview: () => api.leave(env, pull, true),
    apply: () => api.leave(env, pull),
    done: `Took ${name} out of ${env}.`, after,
  })
}

/** Runs the tests of the newest revision again. */
export function testAgain(env: string, after?: () => void) {
  void direct(api.retest(env), `The tests of ${env} run again.`, after)
}

/** Starts an action. Plans are shown first wherever the API offers one. */
export function act(
  action: EnvAction, env: Summary, opts: { component?: string; revision?: number; after?: () => void } = {},
): void {
  const { name } = env
  const { component, revision, after } = opts
  switch (action) {
    case 'start':
      void direct(api.start(name), `Starting ${name}.`, after)
      return
    case 'stop':
      void direct(api.stop(name), `Stopping ${name}. Its data stays.`, after)
      return
    case 'redeploy':
      return propose({
        title: component ? `Redeploy ${component} in ${name}?` : `Redeploy ${name}?`,
        intro: component
          ? 'Its container is recreated on the current revision. It is briefly unavailable. The data stays.'
          : 'Every container is recreated on the current revision. The environment is briefly unavailable. The data stays.',
        verb: component ? `Redeploy ${component}` : 'Redeploy all',
        options: [
          { key: 'refresh_baseline', label: 'Refresh the baseline as well' },
          { key: 'skip_job_wait', label: 'Go ahead while a job is still running' },
        ],
        preview: (on) => api.redeploy(name, { component, ...on, dry_run: true }),
        apply: (on) => api.redeploy(name, { component, ...on }),
        done: `Redeploying ${component ?? name}.`, after,
      })
    case 'refresh':
      return propose({
        title: `Refresh the baseline of ${name}?`,
        intro: 'Components without an override move to the newest set of main images that passed together. Changes of the central catalog are taken over as well.',
        verb: 'Refresh baseline',
        preview: () => api.refresh(name, true),
        apply: () => api.refresh(name),
        done: `Refreshing the baseline of ${name}.`, after,
      })
    case 'rollback': {
      let confirm = false // only what the person saw in the plan
      return propose({
        title: `Roll ${name} back to revision ${revision}?`,
        intro: `A new revision is made with the commits and settings of revision ${revision}. The history stays.`,
        verb: `Roll back to ${revision}`,
        preview: async () => {
          const result = await api.rollback(name, revision!, { dry_run: true })
          confirm = result.plan.destructive
          return result
        },
        apply: () => api.rollback(name, revision!, { confirm }),
        done: `Rolling ${name} back to revision ${revision}.`, after,
      })
    }
    case 'save-data':
      return openDialog(SaveDataDialog, { env, after })
    case 'move':
      return openDialog(MoveDialog, { env, after })
    case 'reset-data':
      return openDialog(ResetDialog, { env, after })
    case 'destroy':
      return propose({
        title: `Destroy ${name}?`,
        intro: 'This cannot be undone. Logs and history stay readable until their retention ends.',
        verb: `Destroy ${name}`, danger: true,
        preview: () => api.destroy(name, { dry_run: true }),
        apply: () => api.destroy(name, { confirm: true }),
        lost: async () => [
          ...(await lostWith(name)),
          ...Object.values(env.urls).filter(httpUrl).map((u) => `The address ${new URL(u).host}`),
        ],
        done: `Destroying ${name}.`, after,
      })
    case 'extend':
      return openDialog(ExtendDialog, { env, after })
    default:
      throw new Error(`${action} has its own place in the environment view`)
  }
}
