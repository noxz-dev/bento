<script setup lang="ts">
import { computed } from 'vue'
import { api, type SecretInfo, type Token } from '../api.ts'
import { adminOnly } from '../access.ts'
import { ago, exact, person, until } from '../format.ts'
import { me } from '../session.ts'
import { notify, now, openDialog, useResource, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EgressDialog from '../components/EgressDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'
import SecretDialog from '../components/SecretDialog.vue'
import TokenDialog from '../components/TokenDialog.vue'

const noAdmin = computed(() => adminOnly(me.value.identity))
const catalog = useResource(api.catalog)
const secrets = useResource(async () => (noAdmin.value ? [] : api.secrets()))
const tokens = useResource(api.tokens)
const refused = useResource(api.refusedCalls, { every: () => 30_000 })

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
  <div class="page">
    <h1>Settings</h1>
    <div class="box adapt">
      <section class="cell flush">
        <div class="cell-head">
          <h2>Refused outbound calls</h2>
          <p class="secondary">Hosts that environments tried to reach and that no descriptor allows.</p>
        </div>
        <LoadState :of="refused" what="refused calls" :rows="3" inset v-slot="{ data }">
          <EmptyState v-if="!data.length" title="No call was refused">When a component calls a host it did not declare, it is listed here.</EmptyState>
          <table v-else class="table folds">
            <caption class="sr-only">Refused outbound calls</caption>
            <thead><tr><th>Host</th><th>Environment</th><th class="end">Calls</th><th class="end">Last</th><th><span class="sr-only">Actions</span></th></tr></thead>
            <tbody><tr v-for="c in data" :key="c.env + c.host + c.port">
              <td class="whole wrap-any"><b>{{ c.host }}</b>:{{ c.port }}</td>
              <td data-label="Environment"><RouterLink :to="`/environments/${c.env}`">{{ c.env }}</RouterLink></td>
              <td data-label="Calls" class="end num">{{ c.count }}</td>
              <td data-label="Last" class="end num" :title="exact(c.last)">{{ ago(c.last, now) }}</td>
              <td class="end buttons" :class="{ idle: noAdmin }"><button v-if="!noAdmin" type="button" class="btn" @click="openDialog(EgressDialog, { call: c, catalog: catalog.data.value, after: refused.refresh })">Allow<span class="sr-only"> {{ c.host }}</span></button></td>
            </tr></tbody>
          </table>
          <p v-if="noAdmin && data.length" class="pad hint">An admin can allow a host.</p>
        </LoadState>
      </section>

      <section class="cell flush">
        <div class="cell-head">
          <h2>Tokens</h2>
          <p class="secondary">{{ noAdmin ? 'For agents that work for you, and your own sign-ins.' : 'For agents, pipelines and hosts.' }}</p>
          <button v-if="me.identity.kind === 'user'" type="button" class="btn push" @click="openDialog(TokenDialog, { after: tokens.refresh })"><AppIcon name="plus" />Create token</button>
        </div>
        <LoadState :of="tokens" what="tokens" :rows="3" inset v-slot="{ data }">
          <EmptyState v-if="!data.length" title="No tokens yet">An agent needs one to create environments through the API or MCP.</EmptyState>
          <table v-else class="table folds">
            <caption class="sr-only">Tokens</caption>
            <thead><tr><th>Belongs to</th><th>Use</th><th>Responsible</th><th class="end">Created</th><th class="end">Expires</th><th><span class="sr-only">Actions</span></th></tr></thead>
            <tbody><tr v-for="t in data" :key="t.id">
              <td class="whole wrap-any"><b>{{ person(t.identity) }}</b></td>
              <td data-label="Use">{{ purposes[t.purpose] ?? t.purpose }}</td>
              <td data-label="Responsible" class="wrap-any whole" :class="{ idle: !t.identity.responsible }">{{ t.identity.responsible }}</td>
              <td data-label="Created" class="end num" :title="exact(t.created_at)">{{ ago(t.created_at, now) }}</td>
              <td data-label="Expires" class="end num" :title="t.expires_at && exact(t.expires_at)">{{ until(t.expires_at, now) }}</td>
              <td class="end buttons"><button type="button" class="btn quiet" @click="revoke(t)">Revoke<span class="sr-only"> the token of {{ person(t.identity) }}</span></button></td>
            </tr></tbody>
          </table>
        </LoadState>
      </section>

      <section class="cell flush">
        <div class="cell-head">
          <h2>Secrets</h2>
          <p class="secondary">Values such as sandbox keys. They can be replaced but never read.</p>
          <button v-if="!noAdmin" type="button" class="btn push" @click="setSecret()"><AppIcon name="plus" />Add secret</button>
        </div>
        <p v-if="noAdmin" class="pad secondary">Only admins manage secrets.</p>
        <LoadState v-else :of="secrets" what="secrets" :rows="3" inset v-slot="{ data }">
          <EmptyState v-if="!data.length" title="No secrets yet">Add one when a component’s config refers to <code v-pre>{{ secret.NAME }}</code>.</EmptyState>
          <table v-else class="table folds">
            <caption class="sr-only">Secrets</caption>
            <thead><tr><th>Name</th><th>Components</th><th>Changed</th><th><span class="sr-only">Actions</span></th></tr></thead>
            <tbody><tr v-for="s in data" :key="s.name">
              <td class="whole"><code>{{ s.name }}</code></td>
              <td data-label="Components"><span v-if="!s.grants.length" class="warn">None yet</span>{{ s.grants.join(', ') }}</td>
              <td data-label="Changed"><span :title="exact(s.updated_at)">{{ ago(s.updated_at, now) }}</span> by {{ s.updated_by }}</td>
              <td class="end buttons nowrap"><button type="button" class="btn quiet" @click="setSecret(s)">Replace<span class="sr-only"> {{ s.name }}</span></button><button type="button" class="btn quiet" @click="dropSecret(s)">Delete<span class="sr-only"> {{ s.name }}</span></button></td>
            </tr></tbody>
          </table>
        </LoadState>
      </section>

      <section v-if="!noAdmin" class="cell">
        <div class="cell-head"><h2>Maintenance</h2></div>
        <div class="tasks">
          <p><b>Check the baseline.</b> <span class="secondary">Runs the newest main images together. When they pass, new environments start from them. This also happens every night.</span></p>
          <button type="button" class="btn" :disabled="verify.busy.value" @click="verifyBaseline">Check now</button>
          <p><b>Orphan sweep.</b> <span class="secondary">Continues a sweep that stopped itself. <RouterLink to="/audit?type=sweep">Read the sweep entries</RouterLink></span></p>
          <button type="button" class="btn" @click="sweep">Confirm sweep</button>
        </div>
        <ErrorNotice v-if="verify.error.value" :error="verify.error.value" />
      </section>
    </div>
  </div>
</template>

<style scoped>
b { font-weight: 650; }
.pad { padding: 0.25rem 1rem 1rem; }
.tasks { display: grid; grid-template-columns: minmax(0, 1fr) max-content; align-items: center; gap: 0.75rem 1rem; }
</style>
