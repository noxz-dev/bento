<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, type ChangeResult, type CreateRequest, type Mode } from '../api.ts'
import { duration, goDuration } from '../format.ts'
import { loadMe, me } from '../session.ts'
import { newTarget, readTargets } from '../targets.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import ModeRows from './ModeRows.vue'
import PlanView from './PlanView.vue'
import TargetRows from './TargetRows.vue'

const router = useRouter()
loadMe().catch(() => {}) // the count of owned environments may be old
const catalog = useResource(api.catalog)
const rows = ref([newTarget()])
const name = ref('')
const hours = ref(0)
const modes = ref<Record<string, Mode>>({})
const autoUpdate = ref(true)
const resetOnConflict = ref(false)
const errors = ref<Record<number, string>>({})
const plan = shallowRef<ChangeResult>()
const task = useTask()

const lifetime = computed(() => goDuration(me.value.quota.lifetime))
const lifetimes = [8, 24, 72, 168]
const nameOk = computed(() => !name.value || (/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(name.value) && name.value.length <= 30))
const nameError = ref(false)
const atLimit = computed(() => !!me.value.quota.environments && me.value.environments >= me.value.quota.environments)

// A plan belongs to the form it was made from.
watch([rows, name, hours, modes, autoUpdate, resetOnConflict], () => { plan.value = undefined }, { deep: true })

function request(): CreateRequest | undefined {
  const read = readTargets(rows.value)
  errors.value = read.errors
  const first = rows.value[0]!
  if (read.value && !Object.keys(read.value.overrides).length && !Object.keys(read.value.repositories).length) {
    errors.value = { [first.id]: 'Choose a repository or component and enter its branch.' }
  }
  nameError.value = !nameOk.value
  if (Object.keys(errors.value).length || nameError.value) {
    void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus())
    return undefined
  }
  const dedicated = Object.fromEntries(Object.entries(modes.value).filter(([, m]) => m === 'dedicated'))
  return {
    ...read.value!,
    name: name.value || undefined,
    lifetime: hours.value ? `${hours.value}h` : undefined,
    dependencies: Object.keys(dedicated).length ? dedicated : undefined,
    policy: autoUpdate.value && !resetOnConflict.value ? undefined
      : { auto_update: autoUpdate.value, on_schema_conflict: resetOnConflict.value ? 'reset' : 'ask' },
  }
}
async function preview() {
  const req = request()
  if (req) plan.value = await task.run(() => api.create({ ...req, dry_run: true }))
}
async function create() {
  const req = request()
  const made = req && (await task.run(() => api.create(req)))
  if (!made) return
  closeDialog()
  notify(made.changed ? `Creating ${made.name}.` : `${made.name} already exists with these branches.`)
  void router.push(`/environments/${made.name}`)
}
</script>

<template>
  <AppDialog title="Create an environment" wide>
    <LoadState :of="catalog" what="the catalog" v-slot="{ data }">
      <form id="create" class="stack form" novalidate @submit.prevent="plan ? create() : preview()">
        <p v-if="atLimit" class="notice warn">You own {{ me.environments }} of {{ me.quota.environments }} environments. Destroy one before you create another.</p>
        <TargetRows v-model="rows" :catalog="data" :errors="errors" />
        <p class="hint">Everything else runs from the verified baseline of main. Only pushed commits count.</p>
        <div class="field name">
          <label for="env-name">Name, optional</label>
          <input id="env-name" v-model.trim="name" class="input" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="checkout-v2" :aria-invalid="nameError && !nameOk" aria-describedby="env-name-hint" />
          <p id="env-name-hint" :class="nameError && !nameOk ? 'error' : 'hint'">Lowercase letters, digits and hyphens, up to 30. Left empty, it follows the branch name.</p>
        </div>
        <details>
          <summary>Lifetime, databases and updates</summary>
          <div class="stack form">
            <div class="field name">
              <label for="env-life">Lifetime</label>
              <select id="env-life" v-model.number="hours" class="input">
                <option :value="0">Default{{ lifetime ? `, ${duration(lifetime)}` : '' }}</option>
                <option v-for="h in lifetimes" :key="h" :value="h">{{ duration(h * 3_600_000) }}</option>
              </select>
            </div>
            <ModeRows v-model="modes" :catalog="data" />
            <label class="check"><input v-model="autoUpdate" type="checkbox" />Follow new commits on the branches</label>
            <label class="check"><input v-model="resetOnConflict" type="checkbox" />Reset the data without asking when migrations no longer match</label>
          </div>
        </details>
      </form>
    </LoadState>
    <PlanView v-if="plan" :result="plan" />
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button v-if="!plan" type="button" class="btn" :disabled="!catalog.data.value || task.busy.value" @click="preview">Preview plan</button>
      <button type="button" class="btn primary" :disabled="!catalog.data.value || task.busy.value" @click="create">Create{{ plan ? ` ${plan.name}` : ' environment' }}</button>
    </template>
  </AppDialog>
</template>

<style scoped>
.form { gap: 1rem; }
details .form { margin-top: 0.75rem; }
.name { max-width: 24rem; }
</style>
