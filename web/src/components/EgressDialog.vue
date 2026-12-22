<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { api, type CatalogView, type RefusedCall } from '../api.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import SegmentedControl from './SegmentedControl.vue'
import ToggleSwitch from './ToggleSwitch.vue'

/** Allows the host of a refused call, or any host. The API does not list what is allowed, so withdrawing takes the same form. */
const { call, catalog, after } = defineProps<{ call?: RefusedCall; catalog?: CatalogView; after?: () => void }>()
const host = ref(call?.host ?? '')
const port = ref<number | ''>(call?.port ?? '')
const component = ref('*')
const isPrivate = ref(false)
const what = ref<'allow' | 'withdraw'>('allow')
const verb = computed(() => (what.value === 'allow' ? 'Allow' : 'Withdraw'))
const components = Object.entries(catalog?.components ?? {}).filter(([, d]) => d.scope !== 'shared').map(([n]) => n).sort()
const wrong = ref('')
const task = useTask()
async function save() {
  wrong.value = /^(\*\.)?[a-z0-9.-]+$/i.test(host.value) ? '' : 'Enter a host name, such as api.example.com or *.example.com.'
  if (wrong.value) return void nextTick(() => document.getElementById('e-host')?.focus())
  const remove = what.value === 'withdraw'
  await task.run(() => api.allowEgress({
    component: component.value, host: host.value, port: port.value || undefined,
    private: (!remove && isPrivate.value) || undefined, remove: remove || undefined,
  }))
  if (task.error.value) return
  closeDialog()
  notify(remove ? `${host.value} is no longer allowed.` : `Allowed ${host.value}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="call ? `Allow calls to ${call.host}:${call.port}?` : 'Change outbound access'">
    <p class="text-pretty">This counts for every environment<template v-if="call">, not only {{ call.env }}</template>. A host that a component always needs belongs in its descriptor.</p>
    <form id="egress" class="space-y-4" novalidate @submit.prevent="save">
      <template v-if="!call">
        <SegmentedControl v-model="what" label="Change" :choices="[{ value: 'allow', label: 'Allow a host' }, { value: 'withdraw', label: 'Withdraw access' }]" />
        <div class="grid grid-cols-[minmax(0,1fr)_7rem] gap-x-2 gap-y-1">
          <div class="space-y-1"><label for="e-host" class="label">Host</label><input id="e-host" v-model.trim="host" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="api.example.com" :aria-invalid="!!wrong" aria-describedby="e-host-e"></div>
          <div class="space-y-1"><label for="e-port" class="label">Port</label><input id="e-port" v-model.number="port" class="field" type="number" min="1" max="65535" inputmode="numeric" placeholder="80, 443"></div>
          <p id="e-host-e" class="mistake col-span-full">{{ wrong }}</p>
        </div>
      </template>
      <div class="space-y-1"><label for="e-comp" class="label">For</label>
        <select id="e-comp" v-model="component" class="select-field"><option value="*">Every component</option><option v-for="c in components" :key="c">{{ c }}</option></select></div>
      <div v-if="what === 'allow'" class="card"><ToggleSwitch v-model="isPrivate" class="min-h-11 w-full flex-row-reverse justify-between gap-3 px-3.5 py-2"><span class="text-ui text-zinc-900 dark:text-zinc-100">Also when the name leads to a private address</span></ToggleSwitch></div>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button form="egress" class="main-button" :disabled="task.busy.value">{{ verb }} {{ host || 'host' }}</button>
    </template>
  </AppDialog>
</template>
