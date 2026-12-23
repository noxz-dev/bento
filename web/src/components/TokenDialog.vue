<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { api, type TokenRequest } from '../api.ts'
import { me } from '../session.ts'
import { closeDialog, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import SecretText from './SecretText.vue'
import SegmentedControl from './SegmentedControl.vue'
import ToggleSwitch from './ToggleSwitch.vue'

const { after } = defineProps<{ after?: () => void }>()
const kinds: { value: TokenRequest['kind']; label: string; id: string; example: string; text: string }[] = [
  { value: 'agent', label: 'Agent', id: 'Agent name', example: 'review-bot', text: 'Creates and controls environments of its own, within the agent limits. You can manage them too.' },
  { value: 'pipeline', label: 'Pipeline', id: 'Repository', example: 'api', text: 'Reports finished image builds of one repository. It can do nothing else.' },
  { value: 'runner', label: 'Host', id: 'Host name', example: 'host-2', text: 'Joins one new host, once.' },
]
const { protocol, hostname, origin } = window.location
const ownMachine = hostname === 'localhost' || hostname.endsWith('.localhost') || hostname.startsWith('127.')
const joinCommand = `bento runner join ${origin}${protocol === 'http:' && !ownMachine ? ' --insecure-http' : ''}`
const admin = me.value.identity.admin
const kind = ref<TokenRequest['kind']>('agent')
const about = computed(() => kinds.find((k) => k.value === kind.value)!)
const name = ref('')
const responsible = ref(me.value.identity.id)
const days = ref(90)
const platform = ref(false)
const wrong = ref('')
const token = ref('')
const task = useTask()

async function create() {
  wrong.value = name.value ? '' : `Enter the ${about.value.id.toLowerCase()}, such as ${about.value.example}.`
  if (wrong.value) return void nextTick(() => document.getElementById('t-name')?.focus())
  const made = await task.run(() => api.createToken({
    kind: kind.value, id: name.value,
    responsible: kind.value === 'agent' ? responsible.value : undefined,
    platform: (kind.value === 'runner' && platform.value) || undefined,
    ttl: kind.value === 'runner' || !days.value ? undefined : `${days.value * 24}h`,
  }))
  if (!made) return
  token.value = made.token
  after?.()
}
</script>

<template>
  <AppDialog :title="token ? `Token for ${name}` : 'Create a token'">
    <template v-if="token">
      <p class="font-medium">Copy it now. It is not shown again.</p>
      <div class="card py-1.5 pr-1.5 pl-3.5"><SecretText :value="token" what="the token" /></div>
      <p v-if="kind === 'runner'" class="hint">On the new server, run <code class="code">{{ joinCommand }}</code> and enter the token. It works once.</p>
      <p v-else class="hint">{{ about.text }}</p>
    </template>
    <form v-else id="token" class="space-y-4" novalidate @submit.prevent="create">
      <div v-if="admin" class="space-y-1.5"><p class="label">For</p><SegmentedControl v-model="kind" label="For" :choices="kinds" /></div>
      <p class="hint">{{ about.text }}</p>
      <div class="space-y-1">
        <label for="t-name" class="label">{{ about.id }}</label>
        <input id="t-name" v-model.trim="name" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" :placeholder="about.example" :aria-invalid="!!wrong" aria-describedby="t-name-e">
        <p id="t-name-e" class="mistake">{{ wrong }}</p>
      </div>
      <div v-if="admin && kind === 'agent'" class="space-y-1"><label for="t-resp" class="label">Responsible person</label><input id="t-resp" v-model.trim="responsible" class="field" type="email" autocomplete="off"></div>
      <div v-if="kind === 'runner'" class="space-y-1.5">
        <div class="card"><ToggleSwitch v-model="platform" class="min-h-11 w-full flex-row-reverse justify-between gap-3 px-3.5 py-2"><span class="text-ui text-zinc-900 dark:text-zinc-100">Also runs the shared servers</span></ToggleSwitch></div>
        <p v-if="platform" class="hint">This host receives the admin passwords of the shared databases and brokers. Only one host can do this.</p>
      </div>
      <div v-if="kind !== 'runner'" class="space-y-1"><label for="t-days" class="label">Valid for</label>
        <select id="t-days" v-model.number="days" class="select-field"><option :value="1">1 day</option><option :value="30">30 days</option><option :value="90">90 days</option><option :value="365">1 year</option></select></div>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button v-if="token" type="button" class="main-button" @click="closeDialog">Done</button>
      <template v-else>
        <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
        <button form="token" class="main-button" :disabled="task.busy.value">Create token</button>
      </template>
    </template>
  </AppDialog>
</template>
