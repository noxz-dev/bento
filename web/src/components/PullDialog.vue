<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { api, type CreateRequest, type PullRequest } from '../api.ts'
import { validName } from '../targets.ts'
import { moving, pullId, pullName } from '../pulls.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import DataSelect from './DataSelect.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'
import SegmentedControl from './SegmentedControl.vue'

/** Shows what an environment with these pull requests would be, and makes it. `into` fixes the environment. */
const { pulls, into, existing = false } = defineProps<{ pulls: PullRequest[]; into?: string; existing?: boolean }>()
const router = useRouter()
const target = ref<'new' | 'existing'>(into || existing ? 'existing' : 'new')
const name = ref('')
const chosen = ref(into ?? '')
const start = ref('')
const envs = useResource(async () => (await api.environments())
  .filter((e) => e.role === 'editor' && e.name !== 'main' && e.state !== 'destroying' && e.state !== 'destroyed')
  .sort((a, b) => Number(b.mine) - Number(a.mine) || a.name.localeCompare(b.name)))

const nameOk = computed(() => !name.value || validName(name.value))
const ready = computed(() => (target.value === 'new' ? nameOk.value : !!chosen.value))
const request = computed<CreateRequest>(() => ({
  overrides: {}, pull_requests: pulls.map(({ repo, number }) => ({ repo, number })),
  ...(target.value === 'new' ? { name: name.value || undefined, data: start.value || undefined } : { name: chosen.value, join: true }),
}))
const key = computed(() => (ready.value ? JSON.stringify(request.value) : ''))
const plan = useResource(async () => (ready.value ? api.create({ ...request.value, dry_run: true }) : undefined), { key: () => key.value })
const result = computed(() => (ready.value ? plan.data.value : undefined))
const leaving = computed(() => moving(pulls, result.value?.name))
const components = computed(() => [...new Set(pulls.flatMap((p) => p.components))].sort())

const task = useTask()
async function apply() {
  const made = await task.run(() => api.create(request.value))
  if (!made) return
  closeDialog()
  notify(target.value === 'existing' ? `Added ${pulls.map(pullName).join(', ')} to ${made.name}.` : made.changed ? `Creating ${made.name}.` : `${made.name} already runs this.`)
  void router.push(`/environments/${made.name}`)
}
</script>

<template>
  <AppDialog :title="into ? `Add to ${into}` : pulls.length === 1 ? `Run ${pullName(pulls[0]!)}` : `Run ${pulls.length} pull requests together`" wide>
    <ul class="card divided text-ui">
      <li v-for="p in pulls" :key="pullId(p)" class="px-3 py-2">
        <p class="wrap-anywhere"><span class="font-medium">{{ pullName(p) }}</span> {{ p.title }}</p>
        <p class="hint wrap-anywhere">{{ p.branch }}<template v-if="p.build === 'failed'">. Its last build failed, so there may be no image to run.</template></p>
      </li>
    </ul>
    <p class="hint">{{ components.length ? `${components.join(', ')} ${components.length === 1 ? 'runs' : 'run'} from ${pulls.length === 1 ? 'it' : 'them'}, everything else from the verified baseline of main.` : 'The catalog names no component for this.' }} The environment follows every push{{ target === 'new' ? ', and ends after its last pull request is closed' : '' }}.</p>

    <template v-if="!into">
      <SegmentedControl v-model="target" label="Where to" :choices="[{ value: 'new', label: 'New environment' }, { value: 'existing', label: 'Existing environment' }]" />
      <div v-if="target === 'new'" class="max-w-sm space-y-1">
        <label for="pull-name" class="label">Name, optional</label>
        <!-- Lazy: each name asks the server for a plan. -->
        <input id="pull-name" v-model.trim.lazy="name" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" :placeholder="(!name && result?.name) || ''" :aria-invalid="!nameOk" aria-describedby="pull-name-hint">
        <p id="pull-name-hint" :class="nameOk ? 'hint' : 'mistake'">{{ name === 'main' ? 'main is reserved for the baseline. Choose another name.' : nameOk && result && !name ? `Left empty, it is called ${result.name}.` : 'Lowercase letters, digits and hyphens, up to 30.' }}</p>
      </div>
      <DataSelect v-if="target === 'new'" id="pull-data" v-model="start" />
      <LoadState v-else :of="envs" what="environments" v-slot="{ data }">
        <p v-if="!data.length" class="hint">There is no environment you can change. Create a new one instead.</p>
        <div v-else class="max-w-sm space-y-1">
          <label for="pull-env" class="label">Environment</label>
          <select id="pull-env" v-model="chosen" class="select-field">
            <option value="" disabled>Choose one</option>
            <option v-for="e in data" :key="e.id" :value="e.name">{{ e.name }}{{ e.mine ? ', has your work' : '' }}</option>
          </select>
        </div>
      </LoadState>
    </template>

    <p v-if="leaving.length" class="notice notice-warn"><AppIcon name="alert" /><span class="min-w-0 wrap-anywhere">{{ leaving.map((p) => `${pullName(p)} leaves ${p.environment!.name}`).join(', ') }}. A pull request is in one environment at a time.</span></p>
    <LoadState v-if="ready" :of="plan" what="the plan"><PlanView v-if="result" :result="result" /></LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" class="main-button" :disabled="!result || !!plan.error.value || task.busy.value" @click="apply">{{ target === 'existing' ? `Add to ${chosen || 'environment'}` : `Create ${result?.name ?? 'environment'}` }}</button>
    </template>
  </AppDialog>
</template>
