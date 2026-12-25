<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type HostView, type Summary } from '../api.ts'
import { bytes } from '../format.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'

const { env, after } = defineProps<{ env: Summary; after?: () => void }>()
/** '' lets Bento pick. */
const host = ref('')
const room = (h: HostView) => Math.max(0, h.capacity_bytes - h.reserved_bytes)
const hosts = useResource(async () => (await api.capacity()).hosts
  .filter((h) => h.id !== env.host && h.connected && !h.draining).sort((a, b) => room(b) - room(a)))
const plan = useResource(async () => (hosts.data.value?.length ? api.move(env.name, host.value, true) : undefined),
  { key: () => [!!hosts.data.value, host.value].join() })
const from = computed(() => env.host ?? 'its host')
const task = useTask()
async function move() {
  if (!(await task.run(() => api.move(env.name, host.value)))) return
  closeDialog()
  notify(`Moving ${env.name}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Move ${env.name} to another host`">
    <LoadState :of="hosts" what="the hosts" v-slot="{ data: others }">
      <p v-if="!others.length" class="text-pretty">It runs on {{ from }}, and no other host takes environments now.</p>
      <template v-else>
        <p class="text-pretty">It runs on {{ from }}. The images are fetched first, so it is only unavailable while it changes hosts. Its data and addresses stay the same.</p>
        <div class="max-w-sm space-y-1">
          <label for="move-to" class="label">Host</label>
          <select id="move-to" v-model="host" class="select-field">
            <option value="">The one with the most room</option>
            <option v-for="h in others" :key="h.id" :value="h.id">{{ h.id }}, {{ bytes(room(h)) }} free{{ h.hot_since ? ', busy' : '' }}</option>
          </select>
        </div>
        <LoadState :of="plan" what="the plan"><PlanView v-if="plan.data.value" :result="plan.data.value" /></LoadState>
      </template>
    </LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">{{ hosts.data.value?.length === 0 ? 'Close' : 'Cancel' }}</button>
      <button v-if="hosts.data.value?.length" type="button" class="main-button" :disabled="!plan.data.value || !!plan.error.value || task.busy.value" @click="move">Move</button>
    </template>
  </AppDialog>
</template>
