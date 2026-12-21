<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch } from 'vue'
import { api, type CatalogView, type ChangeResult, type Mode, type Policy, type Status, type UpdateRequest } from '../api.ts'
import { blocked, mayOverride } from '../access.ts'
import { goDuration, short } from '../format.ts'
import { me } from '../session.ts'
import { newTarget, readTargets } from '../targets.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import ModeRows from './ModeRows.vue'
import PlanView from './PlanView.vue'
import TargetRows from './TargetRows.vue'

const { env, catalog, after } = defineProps<{ env: Status; catalog: CatalogView; after?: () => void }>()

const mine = (component: string) => mayOverride(component, env, me.value.identity, catalog)
const current = Object.entries(env.components).filter(([, c]) => c.override).sort(([a], [b]) => a.localeCompare(b))
const removed = ref<string[]>([])
const rows = ref([newTarget()])
const modes = ref<Record<string, Mode>>({ ...env.dependencies })
const policy = ref<Policy>({ ...env.policy })
const idleHours = ref(goDuration(env.policy.idle_stop_after) / 3_600_000)
const modesBlocked = computed(() => blocked('modes', env, me.value.identity))
const errors = ref<Record<number, string>>({})
const plan = shallowRef<ChangeResult>()
const task = useTask()

watch([removed, rows, modes, policy, idleHours], () => { plan.value = undefined }, { deep: true })

const changedModes = computed(() => Object.fromEntries(
  Object.entries(modes.value).filter(([n, m]) => m !== (env.dependencies[n] ?? 'shared'))))

function request(): UpdateRequest | undefined {
  const read = readTargets(rows.value)
  errors.value = read.errors
  if (!read.value) {
    void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus())
    return undefined
  }
  const patch = {
    ...(policy.value.auto_update !== env.policy.auto_update && { auto_update: policy.value.auto_update }),
    ...(policy.value.on_schema_conflict !== env.policy.on_schema_conflict && { on_schema_conflict: policy.value.on_schema_conflict }),
    ...(idleHours.value * 3_600_000 !== goDuration(env.policy.idle_stop_after) && { idle_stop_after: `${idleHours.value}h` }),
  }
  return {
    set: read.value.overrides,
    repositories: read.value.repositories,
    remove: removed.value,
    dependencies: changedModes.value,
    policy: Object.keys(patch).length ? patch : undefined,
  }
}
async function preview() {
  const req = request()
  if (req) plan.value = await task.run(() => api.update(env.name, { ...req, dry_run: true }))
}
async function apply() {
  const req = request()
  if (!req || !(await task.run(() => api.update(env.name, { ...req, confirm: true })))) return
  closeDialog()
  notify(`Changing ${env.name}.`)
  after?.()
}
const nothing = computed(() => !!plan.value && !plan.value.changed && !plan.value.plan.actions.length)
</script>

<template>
  <AppDialog :title="`Change ${env.name}`" wide>
    <form class="stack form" novalidate @submit.prevent="preview">
      <fieldset v-if="current.length">
        <legend class="label">Current overrides</legend>
        <ul>
          <li v-for="[name, c] in current" :key="name">
            <span class="wrap-any"><b>{{ name }}</b> {{ c.ref || 'pinned' }} <code class="secondary">{{ short(c.commit) }}</code></span>
            <label v-if="mine(name)" class="check"><input v-model="removed" type="checkbox" :value="name" />Return {{ name }} to baseline</label>
            <span v-else class="hint">Belongs to someone else</span>
          </li>
        </ul>
      </fieldset>
      <section class="stack">
        <h3>Add or replace an override</h3>
        <TargetRows v-model="rows" :catalog="catalog" :errors="errors" :allowed="mine" />
      </section>
      <p v-if="modesBlocked" class="hint">Database modes and update settings: {{ modesBlocked }}</p>
      <details v-else :open="!!Object.keys(changedModes).length">
        <summary>Databases, updates and idle stop</summary>
        <div class="stack form">
          <ModeRows v-model="modes" :catalog="catalog" />
          <p v-if="Object.keys(changedModes).length" class="notice warn">The data does not move along. {{ Object.keys(changedModes).join(', ') }} starts empty and the migrations run again.</p>
          <label class="check"><input v-model="policy.auto_update" type="checkbox" />Follow new commits on the branches</label>
          <label class="check"><input v-model="policy.on_schema_conflict" type="checkbox" true-value="reset" false-value="ask" />Reset the data without asking when migrations no longer match</label>
          <div class="field idle">
            <label for="idle">Stop after this many idle hours</label>
            <input id="idle" v-model.number="idleHours" class="input" type="number" min="0.5" step="0.5" inputmode="decimal" />
          </div>
        </div>
      </details>
    </form>
    <PlanView v-if="plan" :result="plan" />
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button v-if="!plan" type="button" class="btn primary" :disabled="task.busy.value" @click="preview">Preview changes</button>
      <button v-else-if="!nothing" type="button" class="btn" :class="plan.plan.destructive ? 'danger' : 'primary'" :disabled="task.busy.value" @click="apply">Apply changes</button>
    </template>
  </AppDialog>
</template>

<style scoped>
.form { gap: 1.1rem; }
details .form { margin-top: 0.75rem; }
fieldset { margin: 0; padding: 0; border: 0; min-width: 0; }
legend { padding: 0; }
li { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 0.15rem 1rem; padding: 0.3rem 0; border-bottom: 1px solid var(--color-separator); }
b { font-weight: 650; }
.idle { max-width: 16rem; }
</style>
