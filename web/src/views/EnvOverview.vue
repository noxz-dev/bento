<script setup lang="ts">
import { computed } from 'vue'
import type { ComponentStatus, Member } from '../api.ts'
import { act, takeOut } from '../actions.ts'
import { blocked, httpUrl } from '../access.ts'
import { useEnv } from '../env.ts'
import { actor, ago, bytes, closeToLimit, duration, exact, goDuration, person, short, until } from '../format.ts'
import { now, openDialog } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import JoinDialog from '../components/JoinDialog.vue'
import LifecycleSteps from '../components/LifecycleSteps.vue'
import ProblemPanel from '../components/ProblemPanel.vue'
import SecretText from '../components/SecretText.vue'
import StateMark from '../components/StateMark.vue'
import TestsPanel from '../components/TestsPanel.vue'

const { env, refresh } = useEnv()

const broken = new Set(['failed', 'unhealthy', 'restarting', 'exited', 'waiting_image'])
const rank = (c: ComponentStatus) => (broken.has(c.state) ? 0 : c.override ? 1 : c.kind === 'service' ? 2 : 3)
const components = computed(() => Object.entries(env.value.components)
  .sort(([a, x], [b, y]) => rank(x) - rank(y) || a.localeCompare(b)))

function source(c: ComponentStatus): string {
  if (!c.override) return 'Baseline'
  const { kind, id } = actor(c.source)
  return kind === 'pr' ? `Pull request ${id.replace('#', ' #')}` : id
}
const joined: Record<Member['joined_by'], string> = {
  tag: 'by its title tag', comment: 'by a comment', suggestion: 'from the dashboard', cli: 'from the command line',
}
const prState: Record<Member['state'], string> = { open: 'Open', completed: 'Merged', abandoned: 'Abandoned' }
const why = (a: 'change' | 'refresh' | 'redeploy' | 'extend') => blocked(a, env.value)
const updating = computed(() => env.value.applied_revision > 0 && env.value.applied_revision !== env.value.revision)
/** The sizes can name a database that nothing uses any more. */
const dependencies = computed(() => [...new Set([...Object.keys(env.value.dependencies), ...Object.keys(env.value.data_bytes)])].sort()
  .map((d) => [d, env.value.dependencies[d] ?? 'shared'] as const))
const idle = computed(() => goDuration(env.value.policy.idle_stop_after))
</script>

<template>
  <div class="grid items-start gap-5 min-[70rem]:grid-cols-[minmax(0,1fr)_17.5rem] xl:grid-cols-[minmax(0,1fr)_20rem]">
    <div class="min-w-0 space-y-5">
      <ProblemPanel v-if="env.problem || env.reason" :env="env" />
      <AppPanel :title="env.state === 'stopped' ? 'Stopped' : env.state === 'destroying' ? 'Being destroyed' : `Revision ${env.revision}`" :hint="updating ? `Revision ${env.applied_revision} is the last one that was ready.` : undefined">
        <div class="space-y-3 p-3.5 text-ui">
          <LifecycleSteps :env="env" />
          <p v-if="env.state === 'stopped'">The containers are stopped and hold no memory. The data is kept. <template v-if="env.asleep">Nobody used it for a while. Open its address to start it again, or push</template><template v-else>Start it, or push</template> to one of its branches.</p>
          <p v-if="env.state === 'destroying'">Routes, containers, databases and credentials are being removed.</p>
          <p v-if="env.queue_position" class="notice"><AppIcon name="history" /><span>Number {{ env.queue_position }} in the queue. It starts when memory frees up.</span></p>
          <p v-if="env.waiting_for.length" class="notice"><AppIcon name="history" /><span>Waiting for the pipeline to push {{ env.waiting_for.length === 1 ? 'the image' : 'the images' }} of <span class="font-medium">{{ env.waiting_for.join(', ') }}</span>.</span></p>
          <p v-if="env.behind.includes('baseline')" class="notice notice-warn"><AppIcon name="alert" /><span>The baseline refresh was skipped, because it would put the migrator branch behind main. Merge main into that branch.</span></p>
          <div v-if="env.old_catalog.length && env.state !== 'destroying'" class="notice flex-wrap">
            <AppIcon name="info" />
            <span class="min-w-0 flex-1 basis-60">The catalog now describes <span class="font-medium">{{ env.old_catalog.join(', ') }}</span> differently. This environment keeps the old description until it is refreshed.</span>
            <button v-if="!why('refresh')" type="button" class="outline-button" @click="act('refresh', env, { after: refresh })">Refresh</button>
          </div>
        </div>
      </AppPanel>

      <TestsPanel v-if="env.tests" :tests="env.tests" />

      <AppPanel title="Components" :hint="`${components.filter(([, c]) => c.override).length} of ${components.length} run a branch`">
        <table class="table folds">
          <caption class="sr-only">Components</caption>
          <thead><tr><th>Component</th><th>State</th><th>Commit</th><th>From</th><th class="end">Memory</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody>
            <tr v-for="[name, c] in components" :key="name">
              <td class="whole"><span class="flex items-center gap-2"><i class="size-2.5 shrink-0 rounded-[3px]" :class="c.override ? 'bg-accent-500 dark:bg-accent-400' : 'bg-zinc-200 dark:bg-zinc-700'" aria-hidden="true" /><span class="font-medium wrap-anywhere">{{ name }}</span><span v-if="c.kind === 'job'" class="tag">Job</span></span></td>
              <td data-label="State">
                <StateMark :state="c.state" />
                <p v-if="c.state === 'asleep'" class="hint">Wakes with the next request</p>
                <p v-if="c.exit_code" class="hint">Exit code {{ c.exit_code }}</p>
                <p v-if="c.restarts" class="hint">{{ c.restarts === 1 ? '1 restart' : `${c.restarts} restarts` }}</p>
              </td>
              <td data-label="Commit"><code class="code" :title="c.commit">{{ short(c.commit) }}</code><p v-if="c.override && c.ref" class="hint wrap-anywhere">{{ c.ref }}</p></td>
              <td data-label="From">
                <span class="wrap-anywhere" :class="!c.override && 'quiet'">{{ source(c) }}</span>
                {{ ' ' }}<span v-if="c.pinned" class="tag" title="Stays on this commit"><AppIcon name="pin" class="size-3" />Pinned</span>
                <p v-if="c.behind" class="hint">{{ c.behind === 1 ? '1 commit' : `${c.behind} commits` }} behind main</p>
                <p v-if="c.descriptor_origin" class="hint">{{ { branch: 'Descriptor from its branch', main: 'Descriptor from main', central: 'Descriptor from the catalog' }[c.descriptor_origin] }}</p>
              </td>
              <td data-label="Memory" class="end whitespace-nowrap tabular-nums" :class="{ none: !c.memory_bytes }">
                <template v-if="c.memory_bytes">
                  {{ bytes(c.memory_bytes) }} <span class="quiet">of {{ bytes(c.limit_bytes) }}</span>
                  <span class="mt-1 block h-1 overflow-hidden rounded-full bg-zinc-200 dark:bg-zinc-700" aria-hidden="true"><i class="block h-full rounded-full" :class="closeToLimit(c.memory_bytes, c.limit_bytes ?? 0) ? 'bg-warn' : 'bg-zinc-400 dark:bg-zinc-500'" :style="{ width: `${Math.min(100, (100 * c.memory_bytes) / (c.limit_bytes || c.memory_bytes))}%` }" /></span>
                </template>
              </td>
              <td class="buttons"><span class="inline-flex">
                <button v-if="c.kind === 'service' && !why('redeploy')" type="button" class="icon-button size-7" :aria-label="`Redeploy ${name}`" title="Redeploy" @click="act('redeploy', env, { component: name, after: refresh })"><AppIcon name="refresh" small /></button>
                <RouterLink class="quiet-button" :to="{ name: 'logs', params: { env: env.name }, query: { component: name } }">Logs<span class="sr-only"> of {{ name }}</span></RouterLink>
              </span></td>
            </tr>
          </tbody>
        </table>
      </AppPanel>

      <AppPanel title="Pull requests">
        <template v-if="!why('change')" #actions><button type="button" class="outline-button" @click="openDialog(JoinDialog, { env })">Add pull requests</button></template>
        <p v-if="!env.members.length" class="hint px-3.5 py-3">None. <template v-if="env.name === 'main'">This environment runs main only.</template><template v-else>Add open ones here, or put <code class="code">[env:{{ env.name }}]</code> in the title of a pull request.</template></p>
        <ul class="divided text-ui">
          <li v-for="m in env.members" :key="`${m.repo}#${m.number}`" class="flex items-start gap-2 px-3.5 py-2">
            <div class="min-w-0 flex-1">
              <p>
                <a v-if="httpUrl(m.url)" :href="m.url" target="_blank" rel="noopener" class="link">{{ m.repo }} #{{ m.number }}</a><span v-else class="font-medium">{{ m.repo }} #{{ m.number }}</span>
                {{ m.title }} <span v-if="m.state !== 'open'" class="tag">{{ prState[m.state] }}</span>
              </p>
              <p class="hint wrap-anywhere">{{ person(m.author) }} joined {{ joined[m.joined_by] }}. {{ m.branch }} at <code class="code">{{ short(m.head) }}</code>.<template v-if="m.merge_commit"> Merged as <code class="code">{{ short(m.merge_commit) }}</code>, held until main has its image.</template></p>
            </div>
            <button v-if="m.state === 'open' && env.role === 'editor' && env.state !== 'destroying'" type="button" class="quiet-button" @click="takeOut(env.name, m, refresh)">Take out<span class="sr-only"> {{ m.repo }} #{{ m.number }}</span></button>
          </li>
        </ul>
      </AppPanel>
    </div>

    <div class="grid min-w-0 gap-5 sm:max-[70rem]:grid-cols-2">
      <AppPanel title="Addresses">
        <p v-if="!Object.keys(env.urls).length" class="hint px-3.5 py-3">They open with the expose step.</p>
        <dl v-else class="facts"><template v-for="(url, expose) in env.urls" :key="expose"><dt>{{ expose }}</dt><dd class="tools"><SecretText :value="url" :what="`the ${expose} address`" address /></dd></template></dl>
      </AppPanel>
      <AppPanel title="Test login">
        <dl v-if="env.login" class="facts">
          <template v-if="env.login.username"><dt>User name</dt><dd class="tools"><SecretText :value="env.login.username" what="the user name" /></dd></template>
          <template v-if="env.login.password"><dt>Password</dt><dd class="tools"><SecretText :value="env.login.password" what="the password" secret /></dd></template>
          <template v-if="env.login.token"><dt>Token</dt><dd class="tools"><SecretText :value="env.login.token" what="the token" secret /></dd></template>
          <template v-if="env.login.expires_at"><dt>Valid</dt><dd :title="exact(env.login.expires_at)">Ends {{ until(env.login.expires_at, now) }}</dd></template>
        </dl>
        <p v-else class="hint px-3.5 py-3">{{ env.role === 'reader' ? 'Only an admin sees the login.' : 'It exists once the bootstrap step has run.' }}</p>
      </AppPanel>
      <AppPanel title="Created by">
        <p class="px-3.5 py-2.5 text-ui wrap-anywhere" :title="env.creator.id">{{ person(env.creator) }}<template v-if="env.creator.kind === 'agent'">{{ ' ' }}<span class="tag">Agent</span><span v-if="env.creator.responsible" class="hint block">Works for {{ env.creator.responsible }}</span></template></p>
      </AppPanel>
      <AppPanel title="Lifetime">
        <template v-if="!why('extend')" #actions><button type="button" class="quiet-button" @click="act('extend', env, { after: refresh })">Extend<span class="sr-only"> lifetime</span></button></template>
        <dl class="facts">
          <dt>Expires</dt><dd :title="env.expires_at && exact(env.expires_at)">{{ env.expires_at ? until(env.expires_at, now) : 'With its last pull request' }}</dd>
          <dt>Idle stop</dt><dd>{{ idle ? `After ${duration(idle)}` : 'Off' }}</dd>
          <dt>Last used</dt><dd :title="exact(env.last_used)">{{ ago(env.last_used, now) }}</dd>
          <dt>Created</dt><dd :title="exact(env.created_at)">{{ ago(env.created_at, now) }}</dd>
        </dl>
      </AppPanel>
      <AppPanel title="Setup">
        <dl class="facts">
          <dt>Host</dt><dd>{{ env.host || 'None' }}<template v-if="env.move_to">, moving to {{ env.move_to }}</template></dd>
          <dt>Reserved</dt><dd>{{ env.reserved_bytes ? bytes(env.reserved_bytes) : 'Nothing' }}</dd>
          <template v-for="[d, mode] in dependencies" :key="d"><dt>{{ d }}</dt><dd>{{ mode === 'dedicated' ? 'Dedicated' : 'Shared' }}<span v-if="env.data_bytes[d]" class="quiet">, {{ bytes(env.data_bytes[d]) }}</span></dd></template>
          <template v-if="env.data"><dt>Started with</dt><dd class="wrap-anywhere"><RouterLink to="/saved-data" class="link">{{ env.data }}</RouterLink></dd></template>
          <dt>Baseline</dt><dd>{{ env.baseline.ref }}, <span :title="exact(env.baseline.pinned_at)">{{ ago(env.baseline.pinned_at, now) }}</span></dd>
          <dt>New commits</dt><dd>{{ env.policy.auto_update ? 'Deployed by themselves' : 'Not followed' }}</dd>
          <dt>Migrations differ</dt><dd>{{ env.policy.on_schema_conflict === 'reset' ? 'Resets the data' : 'Asks first' }}</dd>
          <dt>Seed set</dt><dd>{{ env.policy.seed || 'none' }}</dd>
        </dl>
      </AppPanel>
    </div>
  </div>
</template>

<style scoped>
@reference '../style.css';
.facts {
  @apply grid grid-cols-[max-content_minmax(0,1fr)] gap-x-4 px-3.5 py-1.5 text-ui;
  & > dt { @apply quiet py-1; }
  & > dd { @apply py-1 wrap-anywhere; }
  & > .tools { @apply -mr-2 py-0; }
}
</style>
