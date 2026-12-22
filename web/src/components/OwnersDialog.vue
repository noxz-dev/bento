<script setup lang="ts">
import { nextTick, ref, useId } from 'vue'
import { api, type Identity, type Status } from '../api.ts'
import { person } from '../format.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'

const { env, after } = defineProps<{ env: Status; after?: () => void }>()
const owners = ref<Identity[]>([...env.owners])
const added = ref('')
const wrong = ref('')
const id = useId()
const task = useTask()

function add(): boolean {
  const mail = added.value.trim().toLowerCase()
  if (!/^\S+@\S+$/.test(mail)) {
    wrong.value = 'Enter an e-mail address, such as anna@example.com.'
    void nextTick(() => document.getElementById(id)?.focus())
    return false
  }
  if (!owners.value.some((o) => o.kind === 'user' && o.id === mail)) owners.value.push({ kind: 'user', id: mail })
  added.value = wrong.value = ''
  return true
}
async function save() {
  if (added.value.trim() && !add()) return
  if (!(await task.run(() => api.setOwners(env.name, owners.value)))) return
  closeDialog()
  notify(`Saved the owners of ${env.name}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Owners of ${env.name}`">
    <p class="text-pretty">Owners control the environment fully. It counts against the limit of the first one.</p>
    <ul class="card divided">
      <li v-for="(o, i) in owners" :key="o.kind + o.id" class="flex min-h-11 items-center gap-2 py-1 pr-1.5 pl-3.5">
        <span class="min-w-0 flex-1 text-ui wrap-anywhere">{{ person(o) }} <span v-if="o.name" class="quiet text-xs">{{ o.id }}</span> <span v-if="i === 0" class="tag">Counts for the limit</span></span>
        <button v-if="i" type="button" class="quiet-button" @click="owners.unshift(...owners.splice(i, 1))">Make first</button>
        <button v-if="owners.length > 1" type="button" class="icon-button size-7" :aria-label="`Remove ${person(o)}`" title="Remove" @click="owners.splice(i, 1)"><AppIcon name="close" small /></button>
      </li>
    </ul>
    <form class="space-y-1" novalidate @submit.prevent="add">
      <label :for="id" class="label">Add an owner by e-mail</label>
      <div class="flex gap-2">
        <input :id="id" v-model="added" class="field" type="email" inputmode="email" autocomplete="off" placeholder="anna@example.com" :aria-invalid="!!wrong" :aria-describedby="`${id}-e`">
        <button class="outline-button h-auto px-3.5">Add</button>
      </div>
      <p :id="`${id}-e`" class="mistake">{{ wrong }}</p>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" class="main-button" :disabled="task.busy.value" @click="save">Save owners</button>
    </template>
  </AppDialog>
</template>
