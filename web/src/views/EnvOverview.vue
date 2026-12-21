<script setup lang="ts">
import { computed } from 'vue'
import type { ComponentStatus, Member } from '../api.ts'
import { act } from '../actions.ts'
import { blocked, httpUrl } from '../access.ts'
import { useEnv } from '../env.ts'
import { actor, ago, bytes, duration, exact, goDuration, person, short, until } from '../format.ts'
import { me } from '../session.ts'
import { now } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import LifecycleSteps from '../components/LifecycleSteps.vue'
import ProblemPanel from '../components/ProblemPanel.vue'
import SecretText from '../components/SecretText.vue'
import StateMark from '../components/StateMark.vue'

const { env, catalog, refresh } = useEnv()

const broken = new Set(['failed', 'unhealthy', 'restarting', 'exited', 'waiting_image'])
const rank = (c: ComponentStatus) => (broken.has(c.state) ? 0 : c.override ? 1 : c.kind === 'service' ? 2 : 3)
const components = computed(() => Object.entries(env.value.components)
  .sort(([a, x], [b, y]) => rank(x) - rank(y) || a.localeCompare(b)))

function source(c: ComponentStatus): string {
  if (!c.override) return 'Baseline'
  const { kind, id } = actor(c.source)
  return kind === 'pr' ? `Pull request ${id.replace('#', ' #')}` : id || c.source
}
const joined: Record<Member['joined_by'], string> = {
  tag: 'by its title tag', comment: 'by a comment', suggestion: 'by a suggested join', cli: 'from the command line',
}
const prState: Record<Member['state'], string> = { open: 'Open', completed: 'Merged', abandoned: 'Abandoned' }
const why = (a: 'redeploy' | 'extend' | 'owners') => blocked(a, env.value, me.value.identity)
const updating = computed(() => env.value.applied_revision > 0 && env.value.applied_revision !== env.value.revision)
const dedicated = computed(() => Object.entries(env.value.dependencies).sort())
const idle = computed(() => goDuration(env.value.policy?.idle_stop_after))
</script>

<template>
  <div class="box layout">
    <div class="column adapt">
      <ProblemPanel v-if="env.problem || env.reason" :env="env" />
      <section class="cell">
        <div class="cell-head">
          <h2>{{ env.state === 'stopped' ? 'Stopped' : env.state === 'destroying' ? 'Being destroyed' : `Revision ${env.revision}` }}</h2>
          <p v-if="updating" class="secondary">Revision {{ env.applied_revision }} is the last one that was ready.</p>
        </div>
        <LifecycleSteps :env="env" />
        <p v-if="env.state === 'stopped'">The containers are stopped and hold no memory. The data is kept. Start it, or push to one of its branches.</p>
        <p v-if="env.state === 'destroying'">Routes, containers, databases and credentials are being removed.</p>
        <p v-if="env.queue_position" class="notice below"><AppIcon name="history" /><span>Number {{ env.queue_position }} in the queue. It starts when memory frees up.</span></p>
        <p v-if="env.waiting_for.length" class="notice below"><AppIcon name="history" /><span>Waiting for the pipeline to push {{ env.waiting_for.length === 1 ? 'the image' : 'the images' }} of <b>{{ env.waiting_for.join(', ') }}</b>.</span></p>
        <p v-if="env.behind.includes('baseline')" class="notice warn below"><AppIcon name="alert" /><span>The baseline refresh was skipped, because it would put the migrator branch behind main. Merge main into that branch.</span></p>
      </section>
      <section class="cell flush">
        <div class="cell-head"><h2>Components</h2><p class="secondary">{{ components.filter(([, c]) => c.override).length }} of {{ components.length }} run a branch</p></div>
        <table class="table folds components">
          <caption class="sr-only">Components</caption>
          <thead><tr><th>Component</th><th>State</th><th>Commit</th><th>From</th><th class="end">Memory</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody>
            <tr v-for="[name, c] in components" :key="name">
              <td class="whole"><span class="component"><i class="dot" :class="{ own: c.override }" aria-hidden="true" /><b class="wrap-any">{{ name }}</b> <span v-if="c.kind === 'job'" class="tag">Job</span></span></td>
              <td data-label="State">
                <StateMark :state="c.state" />
                <p v-if="c.exit_code && c.state !== 'healthy'" class="small secondary">Exit code {{ c.exit_code }}</p>
                <p v-if="c.restarts" class="small secondary">{{ c.restarts === 1 ? '1 restart' : `${c.restarts} restarts` }}</p>
              </td>
              <td data-label="Commit"><code :title="c.commit">{{ short(c.commit) }}</code><p v-if="c.override && c.ref" class="small secondary wrap-any">{{ c.ref }}</p></td>
              <td data-label="From">
                <span class="wrap-any">{{ source(c) }}</span>
                <span v-if="c.pinned" class="tag" title="Stays on this commit"><AppIcon name="pin" :size="11" />Pinned</span>
                <p v-if="c.behind" class="small secondary">{{ c.behind === 1 ? '1 commit' : `${c.behind} commits` }} behind main</p>
                <p v-if="c.descriptor_origin === 'branch'" class="small secondary">Descriptor from its branch</p>
              </td>
              <td data-label="Memory" class="end num" :class="{ idle: !c.memory_bytes }">
                <template v-if="c.memory_bytes">
                  {{ bytes(c.memory_bytes) }} <span class="secondary">of {{ bytes(c.limit_bytes) }}</span>
                  <span class="use" aria-hidden="true"><i :class="{ high: c.memory_bytes > (c.limit_bytes ?? 0) * 0.9 }" :style="{ width: `${Math.min(100, (100 * c.memory_bytes) / (c.limit_bytes || c.memory_bytes))}%` }" /></span>
                </template>
              </td>
              <td class="whole"><div class="buttons">
                <RouterLink class="btn quiet" :to="{ name: 'logs', params: { env: env.name }, query: { component: name } }">Logs<span class="sr-only"> of {{ name }}</span></RouterLink>
                <button v-if="c.kind === 'service' && env.role !== 'reader' && !why('redeploy')" type="button" class="btn quiet icon" :aria-label="`Redeploy ${name}`" title="Redeploy" @click="act('redeploy', env, { component: name, after: refresh })"><AppIcon name="refresh" /></button>
              </div></td>
            </tr>
          </tbody>
        </table>
      </section>
      <section class="cell fill">
        <div class="cell-head"><h2>Pull requests</h2></div>
        <p v-if="!env.members.length" class="secondary">None. Put <code>[env:{{ env.name }}]</code> in a pull request title to add one.</p>
        <ul class="members">
          <li v-for="m in env.members" :key="m.repo + m.number">
            <p>
              <a v-if="httpUrl(m.url)" :href="m.url" target="_blank" rel="noopener" class="strong">{{ m.repo }} #{{ m.number }}</a><b v-else>{{ m.repo }} #{{ m.number }}</b>
              {{ m.title }} <span v-if="m.state !== 'open'" class="tag">{{ prState[m.state] }}</span>
            </p>
            <p class="small secondary wrap-any">{{ person(m.author) }} joined {{ joined[m.joined_by] }}. {{ m.branch }} at <code>{{ short(m.head) }}</code>.<template v-if="m.merge_commit"> Merged as <code>{{ short(m.merge_commit) }}</code>, held until main has its image.</template></p>
          </li>
        </ul>
      </section>
    </div>

    <div class="column side">
      <section class="cell">
        <div class="cell-head"><h2>Addresses</h2></div>
        <p v-if="!Object.keys(env.urls).length" class="secondary">They open with the expose step.</p>
        <dl class="stack tight">
          <template v-for="(url, expose) in env.urls" :key="expose"><dt class="label">{{ expose }}</dt><dd><SecretText :value="url" :what="`the ${expose} address`" address /></dd></template>
        </dl>
      </section>
      <section class="cell">
        <div class="cell-head"><h2>Test login</h2></div>
        <dl v-if="env.login" class="stack tight">
          <template v-if="env.login.username"><dt class="label">User name</dt><dd><SecretText :value="env.login.username" what="the user name" /></dd></template>
          <template v-if="env.login.password"><dt class="label">Password</dt><dd><SecretText :value="env.login.password" what="the password" secret /></dd></template>
          <template v-if="env.login.token"><dt class="label">Token</dt><dd><SecretText :value="env.login.token" what="the token" secret /></dd></template>
          <dd v-if="env.login.expires_at" class="hint">Valid until {{ exact(env.login.expires_at) }}</dd>
        </dl>
        <p v-else class="secondary">{{ env.role === 'reader' ? 'Owners and members see the login.' : 'It exists once the bootstrap step has run.' }}</p>
      </section>
      <section class="cell">
        <div class="cell-head"><h2>Owners</h2><button v-if="!why('owners')" type="button" class="btn quiet push" @click="act('owners', env, { after: refresh })">Change<span class="sr-only"> owners</span></button></div>
        <ul><li v-for="o in env.owners" :key="o.kind + o.id" class="wrap-any">{{ person(o) }}<template v-if="o.kind === 'agent'">{{ ' ' }}<span class="tag">Agent</span><span v-if="o.responsible" class="secondary"> of {{ o.responsible }}</span></template></li></ul>
      </section>
      <section class="cell">
        <div class="cell-head"><h2>Lifetime</h2><button v-if="!why('extend')" type="button" class="btn quiet push" @click="act('extend', env, { after: refresh })">Extend<span class="sr-only"> lifetime</span></button></div>
        <dl class="facts">
          <dt>Expires</dt><dd :title="env.expires_at && exact(env.expires_at)">{{ env.expires_at ? until(env.expires_at, now) : 'With its last pull request' }}</dd>
          <dt>Idle stop</dt><dd>{{ idle ? `After ${duration(idle)}` : 'Off' }}</dd>
          <dt>Last used</dt><dd :title="exact(env.last_used)">{{ ago(env.last_used, now) }}</dd>
          <dt>Created</dt><dd :title="exact(env.created_at)">{{ ago(env.created_at, now) }}</dd>
        </dl>
      </section>
      <section class="cell fill">
        <div class="cell-head"><h2>Setup</h2></div>
        <dl class="facts">
          <dt>Host</dt><dd>{{ env.host || 'None' }}</dd>
          <dt>Reserved</dt><dd>{{ env.reserved_bytes ? bytes(env.reserved_bytes) : 'Nothing' }}</dd>
          <template v-for="[d, mode] in dedicated" :key="d"><dt>{{ d }}</dt><dd>{{ mode === 'dedicated' ? 'Dedicated' : 'Shared' }}<span v-if="env.data_bytes[d]" class="secondary">, {{ bytes(env.data_bytes[d]) }}</span></dd></template>
          <dt>Baseline</dt><dd>{{ env.baseline?.ref }}, <span :title="exact(env.baseline?.pinned_at)">{{ ago(env.baseline?.pinned_at, now) }}</span></dd>
          <dt>New commits</dt><dd>{{ env.policy?.auto_update ? 'Deployed by themselves' : 'Not followed' }}</dd>
          <dt>Migrations differ</dt><dd>{{ env.policy?.on_schema_conflict === 'reset' ? 'Resets the data' : 'Asks an owner' }}</dd>
          <dt>Seed</dt><dd>{{ env.policy?.seed || 'none' }}</dd>
        </dl>
        <p v-if="catalog && !dedicated.length" class="hint below">Every database is shared, with one of its own for this environment.</p>
      </section>
    </div>
  </div>
</template>

<style scoped>
.layout { grid-template-columns: minmax(0, 1fr) 20.5rem; }
.column { display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.fill { flex: 1; }
dd + .label { margin-top: 0.35rem; }
.below { margin-top: 0.85rem; }
b { font-weight: 650; }
.component { display: inline-flex; align-items: baseline; gap: 0.5rem; }
.dot { flex: none; width: 11px; height: 11px; border-radius: 2.5px; background: var(--color-cell-base); translate: 0 0.08em; }
.dot.own { background: var(--color-cell-own); }
.use { display: block; height: 4px; margin-top: 0.25rem; border-radius: 2px; background: var(--color-cell-base); overflow: hidden; }
.use i { display: block; height: 100%; background: var(--color-border-strong); }
.use i.high { background: var(--color-warn-text); }
.buttons { display: flex; justify-content: flex-end; margin-block: -0.35rem; }
@container (max-width: 44rem) {
  .components tr { position: relative; }
  .components .buttons { position: absolute; top: 0.25rem; inset-inline-end: 0.5rem; margin: 0; }
}
.members li { padding: 0.45rem 0; border-top: 1px solid var(--color-separator); }
.members li:first-child { border: 0; padding-top: 0; }
@media (max-width: 64rem) { .layout { grid-template-columns: minmax(0, 1fr); } }
@media (min-width: 40rem) and (max-width: 64rem) { .side { display: grid; grid-template-columns: 1fr 1fr; } }
</style>
