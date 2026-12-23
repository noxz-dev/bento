<script setup lang="ts">
import { computed } from 'vue'
import { api, type Token } from '../api.ts'
import { adminOnly } from '../access.ts'
import { ago, exact, person, until } from '../format.ts'
import { me } from '../session.ts'
import { now, openDialog, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import TokenDialog from '../components/TokenDialog.vue'

const noAdmin = computed(() => adminOnly(me.value.identity))
const tokens = useResource(api.tokens)
const purposes: Record<string, string> = {
  login: 'Command line', agent: 'Agent', pipeline: 'Pipeline', runner: 'Host', join: 'Host, not joined yet', 'admin-link': 'Sign-in link', session: 'Browser session', invite: 'Link to choose a password',
}
const revoke = (t: Token) => openDialog(ConfirmDialog, {
  title: `Revoke the token of ${person(t.identity)}?`, verb: 'Revoke token', danger: true, done: `Revoked the token of ${person(t.identity)}.`, after: tokens.refresh,
  text: t.purpose === 'runner' ? 'The host disconnects at once, and its environments move after three minutes.' : 'Whatever uses it is signed out at once.',
  work: () => api.deleteToken(t.id),
})
</script>

<template>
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
</template>
