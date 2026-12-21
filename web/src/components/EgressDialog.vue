<script setup lang="ts">
import { ref } from 'vue'
import { api, type CatalogView, type RefusedCall } from '../api.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'

const { call, catalog, after } = defineProps<{ call: RefusedCall; catalog?: CatalogView; after?: () => void }>()
const component = ref('*')
const isPrivate = ref(false)
const components = Object.entries(catalog?.components ?? {}).filter(([, d]) => d.scope !== 'shared').map(([n]) => n).sort()
const task = useTask()
async function allow() {
  await task.run(() => api.allowEgress({ component: component.value, host: call.host, port: call.port, private: isPrivate.value || undefined }))
  if (task.error.value) return
  closeDialog()
  notify(`Allowed ${call.host}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Allow calls to ${call.host}:${call.port}?`">
    <p>Every environment may then call it, not only {{ call.env }}. A component’s descriptor is the lasting place for hosts it always needs.</p>
    <div class="field"><label for="e-comp">For</label>
      <select id="e-comp" v-model="component" class="input"><option value="*">Every component</option><option v-for="c in components" :key="c">{{ c }}</option></select></div>
    <label class="check"><input v-model="isPrivate" type="checkbox" />Also allow it when the name leads to a private address</label>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button type="button" class="btn primary" :disabled="task.busy.value" @click="allow">Allow {{ call.host }}</button>
    </template>
  </AppDialog>
</template>
