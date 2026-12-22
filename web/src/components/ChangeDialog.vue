<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch } from 'vue'
import { api, type CatalogView, type ChangeResult, type Mode, type Policy, type Status, type UpdateRequest } from '../api.ts'
import { blocked, mayOverride } from '../access.ts'
import { short } from '../format.ts'
import { policyPatch } from '../policy.ts'
import { me } from '../session.ts'
import { newTarget, readTargets } from '../targets.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'
import ModeRows from './ModeRows.vue'
import PlanView from './PlanView.vue'
import PolicyFields from './PolicyFields.vue'
import TargetRows from './TargetRows.vue'

const { env, catalog, after } = defineProps<{ env: Status; catalog: CatalogView; after?: () => void }>()

const mine = (component: string) => mayOverride(component, env, me.value.identity, catalog)
const current = Object.entries(env.components).filter(([, c]) => c.override).sort(([a], [b]) => a.localeCompare(b))
const removed = ref<string[]>([])
const rows = ref([newTarget()])
const modes = ref<Record<string, Mode>>({ ...env.dependencies })
const policy = ref<Policy>({ ...env.policy })
const modesBlocked = computed(() => blocked('modes', env, me.value.identity))
const errors = ref<Record<number, string>>({})
const plan = shallowRef<ChangeResult>()
const task = useTask()

watch([removed, rows, modes, policy], () => { plan.value = undefined }, { deep: true })

const changedModes = computed(() => Object.fromEntries(
  Object.entries(modes.value).filter(([n, m]) => m !== (env.dependencies[n] ?? 'shared'))))

function request(): UpdateRequest | undefined {
  const read = readTargets(rows.value)
  errors.value = read.errors
  if (!read.value) {
    void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus())
    return undefined
  }
  return {
    set: read.value.overrides,
    repositories: read.value.repositories,
    remove: removed.value,
    dependencies: changedModes.value,
    policy: policyPatch(env.policy, policy.value),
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
    <form class="space-y-5" novalidate @submit.prevent="preview">
      <fieldset v-if="current.length" class="min-w-0">
        <legend class="label mb-1.5">Current overrides</legend>
        <ul class="card divided">
          <li v-for="[name, c] in current" :key="name" class="flex min-h-10 flex-wrap items-center justify-between gap-x-4 px-3.5 py-1 text-ui">
            <span class="min-w-0 wrap-anywhere"><span class="font-medium">{{ name }}</span> {{ c.ref || 'pinned' }} <code class="code quiet">{{ short(c.commit) }}</code></span>
            <label v-if="mine(name)" class="check"><input v-model="removed" type="checkbox" :value="name">Return to baseline<span class="sr-only">: {{ name }}</span></label>
            <span v-else class="hint">Belongs to someone else</span>
          </li>
        </ul>
      </fieldset>
      <section>
        <h3 class="label mb-1.5">Add or replace an override</h3>
        <TargetRows v-model="rows" :catalog="catalog" :errors="errors" :allowed="mine" />
      </section>
      <p v-if="modesBlocked" class="hint">Database modes and update settings: {{ modesBlocked }}</p>
      <details v-else class="group" :open="!!Object.keys(changedModes).length">
        <summary class="quiet-button -ml-1.5 list-none [&::-webkit-details-marker]:hidden"><AppIcon name="down" small class="-rotate-90 transition-[rotate] duration-150 ease-out group-open:rotate-0" />Databases, updates and idle stop</summary>
        <div class="mt-3 space-y-4">
          <ModeRows v-model="modes" :catalog="catalog" />
          <p v-if="Object.keys(changedModes).length" class="notice notice-warn"><AppIcon name="alert" />The data does not move along. {{ Object.keys(changedModes).join(', ') }} starts empty and the migrations run again.</p>
          <PolicyFields v-model="policy" :catalog="catalog" />
        </div>
      </details>
    </form>
    <PlanView v-if="plan" :result="plan" below-form />
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button v-if="!plan" type="button" class="main-button" :disabled="task.busy.value" @click="preview">Preview changes</button>
      <button v-else-if="!nothing" type="button" :class="plan.plan.destructive ? 'danger-button' : 'main-button'" :disabled="task.busy.value" @click="apply">Apply changes</button>
    </template>
  </AppDialog>
</template>
