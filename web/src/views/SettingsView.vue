<script setup lang="ts">
import { computed } from 'vue'
import { api, type SecretInfo, type Token } from '../api.ts'
import { adminOnly } from '../access.ts'
import { compact, textSize, theme, type TextSize, type Theme } from '../display.ts'
import { ago, exact, person, until } from '../format.ts'
import { me } from '../session.ts'
import { notify, now, openDialog, useResource, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EgressDialog from '../components/EgressDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'
import SecretDialog from '../components/SecretDialog.vue'
import SegmentedControl from '../components/SegmentedControl.vue'
import ToggleSwitch from '../components/ToggleSwitch.vue'
import TokenDialog from '../components/TokenDialog.vue'

const noAdmin = computed(() => adminOnly(me.value.identity))
const catalog = useResource(api.catalog)
const secrets = useResource(async () => (noAdmin.value ? [] : api.secrets()))
const tokens = useResource(api.tokens)
const refused = useResource(api.refusedCalls, { every: () => 30_000 })

const appearances: { value: Theme; label: string }[] = [{ value: 'system', label: 'System' }, { value: 'light', label: 'Light' }, { value: 'dark', label: 'Dark' }]
const sizes: { value: TextSize; label: string }[] = [{ value: 'small', label: 'Small' }, { value: 'default', label: 'Default' }, { value: 'large', label: 'Large' }, { value: 'larger', label: 'Larger' }]
const purposes: Record<string, string> = {
  login: 'Command line', agent: 'Agent', pipeline: 'Pipeline', runner: 'Host', join: 'Host, not joined yet', 'admin-link': 'Sign-in link', session: 'Browser session',
}
const setSecret = (secret?: SecretInfo) => openDialog(SecretDialog, { secret, catalog: catalog.data.value, after: secrets.refresh })
const dropSecret = (s: SecretInfo) => openDialog(ConfirmDialog, {
  title: `Delete ${s.name}?`, verb: `Delete ${s.name}`, danger: true, done: `Deleted ${s.name}.`, after: secrets.refresh,
  text: s.grants.length ? `${s.grants.join(', ')} will not start without it. The value cannot be brought back.` : 'The value cannot be brought back.',
  work: () => api.deleteSecret(s.name),
})
const revoke = (t: Token) => openDialog(ConfirmDialog, {
  title: `Revoke the token of ${person(t.identity)}?`, verb: 'Revoke token', danger: true, done: `Revoked the token of ${person(t.identity)}.`, after: tokens.refresh,
  text: t.purpose === 'runner' ? 'The host disconnects at once, and its environments move after three minutes.' : 'Whatever uses it is signed out at once.',
  work: () => api.deleteToken(t.id),
})
const verify = useTask()
async function verifyBaseline() {
  await verify.run(api.verifyBaseline)
  if (!verify.error.value) notify('Checking the newest main images. The result appears in the audit log.')
}
const sweep = () => openDialog(ConfirmDialog, {
  title: 'Remove the orphans that were held back?', verb: 'Remove orphans', danger: true, done: 'The orphan sweep continues.',
  text: 'The sweep stops itself when it would remove more than three environments at once. Read the newest sweep entry in the audit log first: it names what would go.',
  work: api.confirmSweep,
})
</script>

<template>
  <div class="page max-w-5xl">
    <h1 class="page-title">Settings</h1>
    <AppPanel title="Display" hint="Kept in this browser.">
      <div class="divided">
        <div class="row"><span class="text-ui">Appearance</span><SegmentedControl v-model="theme" label="Appearance" :choices="appearances" /></div>
        <div class="row"><span class="text-ui">Text size</span><SegmentedControl v-model="textSize" label="Text size" :choices="sizes" /></div>
        <ToggleSwitch v-model="compact" class="h-12 w-full flex-row-reverse justify-between px-3.5"><span class="text-ui text-zinc-900 dark:text-zinc-100">Compact layout</span></ToggleSwitch>
      </div>
    </AppPanel>

    <AppPanel title="Tokens" :hint="noAdmin ? 'For agents that work for you, and your own sign-ins.' : 'For agents, pipelines and hosts.'">
      <template v-if="me.identity.kind === 'user'" #actions><button type="button" class="outline-button" @click="openDialog(TokenDialog, { after: tokens.refresh })"><AppIcon name="plus" small />Create token</button></template>
      <LoadState :of="tokens" what="tokens" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No tokens yet">An agent needs one to create environments through the API or MCP.</EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Tokens</caption>
          <thead><tr><th>Belongs to</th><th>Use</th><th>Responsible</th><th class="end">Created</th><th class="end">Expires</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody><tr v-for="t in data" :key="t.id">
            <td class="whole font-medium wrap-anywhere">{{ person(t.identity) }}</td>
            <td data-label="Use">{{ purposes[t.purpose] ?? t.purpose }}{{ t.platform ? ', shared servers' : '' }}</td>
            <td data-label="Responsible" class="whole wrap-anywhere" :class="{ none: !t.identity.responsible }">{{ t.identity.responsible }}</td>
            <td data-label="Created" class="end whitespace-nowrap tabular-nums" :title="exact(t.created_at)">{{ ago(t.created_at, now) }}</td>
            <td data-label="Expires" class="end whitespace-nowrap tabular-nums" :title="t.expires_at && exact(t.expires_at)">{{ until(t.expires_at, now) }}</td>
            <td class="buttons"><button type="button" class="quiet-button" @click="revoke(t)">Revoke<span class="sr-only"> the token of {{ person(t.identity) }}</span></button></td>
          </tr></tbody>
        </table>
      </LoadState>
    </AppPanel>

    <AppPanel title="Secrets" hint="Values such as sandbox keys. They can be replaced but never read.">
      <template v-if="!noAdmin" #actions><button type="button" class="outline-button" @click="setSecret()"><AppIcon name="plus" small />Add secret</button></template>
      <p v-if="noAdmin" class="hint px-3.5 py-3">Only admins manage secrets.</p>
      <LoadState v-else :of="secrets" what="secrets" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No secrets yet">Add one when a component’s config refers to <code v-pre class="code">{{ secret.NAME }}</code>.</EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Secrets</caption>
          <thead><tr><th>Name</th><th>Components</th><th>Changed</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody><tr v-for="s in data" :key="s.name">
            <td class="whole"><code class="code font-medium">{{ s.name }}</code></td>
            <td data-label="Components" class="whole"><span v-if="!s.grants.length" class="text-warn-ink">None yet</span>{{ s.grants.join(', ') }}</td>
            <td data-label="Changed" class="whole wrap-anywhere"><span :title="exact(s.updated_at)">{{ ago(s.updated_at, now) }}</span> <span class="quiet">by {{ s.updated_by }}</span></td>
            <td class="buttons"><span class="inline-flex"><button type="button" class="quiet-button" @click="setSecret(s)">Replace<span class="sr-only"> {{ s.name }}</span></button><button type="button" class="quiet-button" @click="dropSecret(s)">Delete<span class="sr-only"> {{ s.name }}</span></button></span></td>
          </tr></tbody>
        </table>
      </LoadState>
    </AppPanel>

    <AppPanel title="Refused outbound calls" hint="Hosts that environments tried to reach and that no descriptor allows.">
      <template #actions><span v-if="noAdmin" class="hint">An admin can allow a host.</span><button v-else type="button" class="outline-button" @click="openDialog(EgressDialog, { catalog: catalog.data.value, after: refused.refresh })">Change access</button></template>
      <LoadState :of="refused" what="refused calls" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No call was refused">When a component calls a host it did not declare, it is listed here.</EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Refused outbound calls</caption>
          <thead><tr><th>Host</th><th>Environment</th><th class="end">Calls</th><th class="end">Last</th><th v-if="!noAdmin"><span class="sr-only">Actions</span></th></tr></thead>
          <tbody><tr v-for="c in data" :key="c.env + c.host + c.port">
            <td class="whole wrap-anywhere"><span class="font-medium">{{ c.host }}</span><span class="quiet">:{{ c.port }}</span></td>
            <td data-label="Environment"><RouterLink class="focus-ring rounded hover:underline" :to="`/environments/${c.env}`">{{ c.env }}</RouterLink></td>
            <td data-label="Calls" class="end tabular-nums">{{ c.count }}</td>
            <td data-label="Last" class="end whitespace-nowrap tabular-nums" :title="exact(c.last)">{{ ago(c.last, now) }}</td>
            <td v-if="!noAdmin" class="buttons"><button type="button" class="quiet-button" @click="openDialog(EgressDialog, { call: c, catalog: catalog.data.value, after: refused.refresh })">Allow<span class="sr-only"> {{ c.host }}</span></button></td>
          </tr></tbody>
        </table>
      </LoadState>
    </AppPanel>

    <AppPanel v-if="!noAdmin" title="Maintenance">
      <div class="divided">
        <div class="row">
          <p class="min-w-0 flex-1 basis-64 text-ui">Check the baseline<span class="hint block">Runs the newest main images together. When they pass, new environments start from them. This also happens every night.</span></p>
          <button type="button" class="outline-button" :disabled="verify.busy.value" @click="verifyBaseline">Check now</button>
        </div>
        <div class="row">
          <p class="min-w-0 flex-1 basis-64 text-ui">Orphan sweep<span class="hint block">Continues a sweep that stopped itself. <RouterLink class="link" to="/audit?type=sweep">Read the sweep entries</RouterLink></span></p>
          <button type="button" class="outline-button" @click="sweep">Confirm sweep</button>
        </div>
      </div>
      <div v-if="verify.error.value" class="p-3 pt-0"><ErrorNotice :error="verify.error.value" /></div>
    </AppPanel>
  </div>
</template>

<style scoped>
@reference '../style.css';
/* A setting: its name, and the control at the end of the line. */
.row { @apply flex min-h-12 flex-wrap items-center justify-between gap-x-3 gap-y-1.5 py-2 pr-2 pl-3.5; }
</style>
