<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, type ChangeResult, type CreateRequest, type Mode } from '../api.ts'
import { duration, goDuration } from '../format.ts'
import { me } from '../session.ts'
import { newTarget, readTargets, validName } from '../targets.ts'
import { closeDialog, focusMistake, notify, useResource, useTask } from '../ui.ts'
import { defaultPolicy, policyPatch } from '../policy.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import DataSelect from './DataSelect.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import ModeRows from './ModeRows.vue'
import PlanView from './PlanView.vue'
import PolicyFields from './PolicyFields.vue'
import TargetRows from './TargetRows.vue'

/** `data` is saved data to start with. */
const props = defineProps<{ data?: string }>()
const router = useRouter()
const catalog = useResource(api.catalog)
const rows = ref([newTarget()])
const name = ref('')
const hours = ref(0)
const start = ref(props.data ?? '')
const modes = ref<Record<string, Mode>>({})
const usual = defaultPolicy(me.value.quota)
const policy = ref({ ...usual })
const errors = ref<Record<number, string>>({})
const plan = shallowRef<ChangeResult>()
const task = useTask()

const lifetime = computed(() => goDuration(me.value.quota.lifetime))
const longest = computed(() => goDuration(me.value.quota.max_lifetime) || Infinity)
const lifetimes = [8, 24, 72, 168, 336].filter((h) => h * 3_600_000 <= longest.value)
const nameOk = computed(() => !name.value || validName(name.value))
const nameError = ref(false)

// A plan belongs to the form it was made from.
let edits = 0
watch([rows, name, hours, modes, policy, start], () => { edits++; plan.value = undefined }, { deep: true })

function request(): CreateRequest | undefined {
  const read = readTargets(rows.value)
  errors.value = read.errors
  const first = rows.value[0]!
  if (read.value && !Object.keys(read.value.overrides).length && !Object.keys(read.value.repositories).length) {
    errors.value = { [first.id]: 'Choose a repository or component and enter its branch.' }
  }
  nameError.value = !nameOk.value
  if (Object.keys(errors.value).length || nameError.value) {
    focusMistake()
    return undefined
  }
  asked.value = name.value
  const dedicated = Object.fromEntries(Object.entries(modes.value).filter(([, m]) => m === 'dedicated'))
  return {
    ...read.value!,
    name: name.value || undefined,
    data: start.value || undefined,
    lifetime: hours.value ? `${hours.value}h` : undefined,
    dependencies: Object.keys(dedicated).length ? dedicated : undefined,
    policy: policyPatch(usual, policy.value),
  }
}
async function preview() {
  const req = request()
  if (!req) return
  const before = edits
  const made = await task.run(() => api.create({ ...req, dry_run: true }))
  if (edits === before) plan.value = made
}
/** The name in the newest request. */
const asked = ref('')
/** Set when the wanted name belongs to an environment with other branches. */
const taken = computed(() => (task.error.value?.reason === 'conflict' && name.value === asked.value ? name.value : ''))
async function create(join = false) {
  const req = request()
  const made = req && (await task.run(() => api.create({ ...req, join: join || undefined })))
  if (!made) return
  closeDialog()
  notify(join ? `Added the branches to ${made.name}.` : made.changed ? `Creating ${made.name}.` : `${made.name} already exists with these branches.`)
  void router.push(`/environments/${made.name}`)
}
</script>

<template>
  <AppDialog title="Create an environment" wide>
    <LoadState :of="catalog" what="the catalog" v-slot="{ data }">
      <form class="space-y-4" novalidate @submit.prevent="plan ? create() : preview()">
        <div>
          <TargetRows v-model="rows" :catalog="data" :errors="errors" />
          <p class="hint mt-1">Everything else runs from the verified baseline of main. Only pushed commits count. Is there a pull request already? <RouterLink to="/pull-requests" class="link">Choose from the open ones</RouterLink>.</p>
        </div>
        <div class="max-w-sm space-y-1">
          <label for="env-name" class="label">Name, optional</label>
          <input id="env-name" v-model.trim="name" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="checkout-v2" :aria-invalid="nameError && !nameOk" aria-describedby="env-name-hint">
          <p id="env-name-hint" :class="nameError && !nameOk ? 'mistake' : 'hint'">{{ name === 'main' ? 'main is reserved for the baseline. Choose another name.' : 'Lowercase letters, digits and hyphens, up to 30. Left empty, it follows the branch name.' }}</p>
        </div>
        <DataSelect id="env-data" v-model="start" />
        <details class="group">
          <summary class="quiet-button -ml-1.5 list-none [&::-webkit-details-marker]:hidden"><AppIcon name="down" small class="-rotate-90 transition-[rotate] duration-150 ease-out group-open:rotate-0" />Lifetime, databases and updates</summary>
          <div class="mt-3 space-y-4">
            <div class="max-w-sm space-y-1">
              <label for="env-life" class="label">Lifetime</label>
              <select id="env-life" v-model.number="hours" class="select-field">
                <option :value="0">Default{{ lifetime ? `, ${duration(lifetime)}` : '' }}</option>
                <option v-for="h in lifetimes" :key="h" :value="h">{{ duration(h * 3_600_000) }}</option>
              </select>
            </div>
            <ModeRows v-model="modes" :catalog="data" />
            <PolicyFields v-model="policy" :catalog="data" />
          </div>
        </details>
      </form>
    </LoadState>
    <PlanView v-if="plan" :result="plan" below-form />
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <p v-if="taken" class="notice"><span class="flex-1">You can add these branches to the environment that has this name instead.</span><button type="button" class="outline-button" :disabled="task.busy.value" @click="create(true)">Add to {{ taken }}</button></p>
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button v-if="!plan" type="button" class="outline-button-large" :disabled="!catalog.data.value || task.busy.value" @click="preview">Preview plan</button>
      <button type="button" class="main-button" :disabled="!catalog.data.value || task.busy.value" @click="create()">Create{{ plan ? ` ${plan.name}` : ' environment' }}</button>
    </template>
  </AppDialog>
</template>
