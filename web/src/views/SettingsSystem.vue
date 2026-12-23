<script setup lang="ts">
import { computed } from 'vue'
import { api, type HostVersion, type SystemView } from '../api.ts'
import { ago, exact, until } from '../format.ts'
import { shortVersion, updateText } from '../upkeep.ts'
import { notify, now, openDialog, useResource, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'
import StateMark from '../components/StateMark.vue'

const system = useResource(api.system, { every: () => 10_000 })
const ready = computed(() => system.data.value?.hosts.filter((h) => h.can_update) ?? [])
const levels = { error: { icon: 'alert', look: 'notice-bad' }, warning: { icon: 'alert', look: 'notice-warn' }, info: { icon: 'info', look: '' } } as const
const states: Record<HostVersion['state'], { mark: 'ready' | 'degraded' | 'pending'; label: string }> = {
  current: { mark: 'ready', label: 'Same as the control service' },
  same_version: { mark: 'ready', label: 'Same version, other platform' },
  outdated: { mark: 'degraded', label: 'Another build' },
  unknown: { mark: 'pending', label: 'Too old to say' },
}

const update = (hosts: HostVersion[], to: string) => openDialog(ConfirmDialog, {
  title: hosts.length === 1 ? `Update ${hosts[0]!.id}?` : `Update ${hosts.length} runners?`, verb: 'Update', text: updateText(hosts, to),
  done: hosts.length === 1 ? `${hosts[0]!.id} starts bento ${shortVersion(to)}.` : `${hosts.length} runners start bento ${shortVersion(to)}.`, after: system.refresh,
  // One after the other, so that a program that does not work stops at the first host.
  work: async () => { for (const h of hosts) await api.updateHost(h.id) },
})
const snap = useTask()
async function snapshot() {
  await snap.run(api.snapshot)
  if (snap.error.value) return
  notify('Took a snapshot.')
  void system.refresh()
}
const ends = (v: SystemView) => [
  { what: 'Certificate', at: v.certificate_ends }, { what: 'Token of the Git host', at: v.git_token_ends },
].filter((e) => e.at)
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
  <LoadState :of="system" what="the system" v-slot="{ data: s }">
    <ul v-if="s.alerts.length || s.notices.length" class="space-y-2" aria-label="What needs attention">
      <li v-for="a in s.alerts" :key="a.rule + a.environment + a.title" class="notice notice-bad">
        <AppIcon name="alert" />
        <div class="min-w-0 flex-1 wrap-anywhere">
          <p class="font-medium">{{ a.title }}</p>
          <p v-if="a.text" class="whitespace-pre-line">{{ a.text }}</p>
          <p class="hint">Since <span :title="exact(a.since)">{{ ago(a.since, now) }}</span><template v-if="a.environment">, <RouterLink class="link" :to="`/environments/${a.environment}`">{{ a.environment }}</RouterLink></template><template v-if="!a.delivered">. No message was sent about it</template></p>
        </div>
      </li>
      <li v-for="n in s.notices" :key="n.kind + n.title" class="notice" :class="levels[n.level].look">
        <AppIcon :name="levels[n.level].icon" />
        <div class="min-w-0 flex-1 wrap-anywhere"><p class="font-medium">{{ n.title }}</p><p v-if="n.text">{{ n.text }}</p></div>
        <RouterLink v-if="n.kind === 'secret'" class="outline-button" to="/settings/secrets">Show secrets</RouterLink>
      </li>
    </ul>
    <p v-else class="notice"><AppIcon name="check" />Nothing needs attention.</p>

    <AppPanel title="Versions" hint="Runners take the program of the control service. Environments keep running while a runner updates.">
      <template v-if="ready.length > 1" #actions><button type="button" class="outline-button" @click="update(ready, s.version)">Update all {{ ready.length }}</button></template>
      <table class="table folds">
        <caption class="sr-only">Versions</caption>
        <thead><tr><th>Part</th><th>Version</th><th>State</th><th>Platform</th><th>Docker</th><th class="end">Started</th><th><span class="sr-only">Actions</span></th></tr></thead>
        <tbody>
          <tr>
            <td class="whole font-medium">Control service</td>
            <td data-label="Version"><code class="code" :title="s.build">{{ s.version }}</code></td>
            <td data-label="State"><StateMark state="ready" label="Running" /></td>
            <td data-label="Platform">{{ s.platform }}</td>
            <td class="none" />
            <td data-label="Started" class="end whitespace-nowrap tabular-nums" :title="exact(s.started_at)">{{ ago(s.started_at, now) }}</td>
            <td class="none" />
          </tr>
          <tr v-for="h in s.hosts" :key="h.id">
            <td class="whole font-medium wrap-anywhere">{{ h.id }}</td>
            <td data-label="Version"><code class="code" :title="h.build">{{ h.version }}</code></td>
            <td data-label="State" class="whole max-w-90">
              <StateMark v-if="!h.connected" state="failed" label="Not connected" /><StateMark v-else :state="states[h.state].mark" :label="states[h.state].label" />
              <p v-if="h.manual" class="hint mt-0.5">{{ h.manual }}</p>
              <p v-if="h.problem" class="mt-0.5 text-xs text-warn-ink">The last update is not in use: {{ h.problem }}</p>
            </td>
            <td data-label="Platform" :class="{ none: !h.platform }">{{ h.platform }}</td>
            <td data-label="Docker">{{ h.docker_version }}</td>
            <td data-label="Started" class="end whitespace-nowrap tabular-nums" :title="exact(h.started_at)">{{ ago(h.started_at, now) }}</td>
            <td class="buttons"><button v-if="h.can_update" type="button" class="outline-button" @click="update([h], s.version)">Update<span class="sr-only"> {{ h.id }}</span></button></td>
          </tr>
        </tbody>
      </table>
      <EmptyState v-if="!s.hosts.length" title="No host has joined">Create a host token under <RouterLink class="link" to="/settings/tokens">Tokens</RouterLink>.</EmptyState>
      <p class="hint border-t border-zinc-200 px-3.5 py-3 dark:border-zinc-700/70">To update the control service, run <code class="code">bento update SSH-HOST --file bento-linux</code> on your computer, or <code class="code">sudo ./bento update</code> with the new program on the server. It backs up first and returns to the old program when the new one does not stay up. Bento does not look for new versions by itself.</p>
    </AppPanel>

    <AppPanel title="Backups and expiry">
      <div class="divided">
        <div class="row">
          <p class="min-w-0 flex-1 basis-64 text-ui">Last snapshot <span :title="s.last_snapshot && exact(s.last_snapshot)">{{ s.last_snapshot ? ago(s.last_snapshot, now) : 'never' }}</span><span class="hint block wrap-anywhere">Bento’s own database, in {{ s.snapshot_to }}. Environments are not in it.<template v-if="s.snapshot_to.startsWith('/')"> That is on the server itself, so copy it elsewhere, or name a bucket in the config file.</template></span></p>
          <button type="button" class="outline-button" :disabled="snap.busy.value" @click="snapshot">Snapshot now</button>
        </div>
        <div class="row"><p class="text-ui">Keep a copy of the key elsewhere<span class="hint block wrap-anywhere">Without <code class="code">{{ s.key_file }}</code> the secrets in a snapshot cannot be read. <code class="code">sudo bento secret rotate-key</code> on the server replaces it.</span></p></div>
        <div v-for="e in ends(s)" :key="e.what" class="row"><span class="text-ui">{{ e.what }}</span><span class="quiet pr-1.5 text-ui" :title="exact(e.at)">Ends {{ until(e.at, now) }}</span></div>
      </div>
      <div v-if="snap.error.value" class="p-3 pt-0"><ErrorNotice :error="snap.error.value" /></div>
    </AppPanel>

    <AppPanel title="Checks">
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
  </LoadState>
</template>

<style scoped>
@reference '../style.css';
/* A setting: its name, and the control at the end of the line. */
.row { @apply flex min-h-12 flex-wrap items-center justify-between gap-x-3 gap-y-1.5 py-2 pr-2 pl-3.5; }
</style>
