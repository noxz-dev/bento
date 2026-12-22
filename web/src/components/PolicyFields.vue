<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView, Policy } from '../api.ts'
import { goDuration } from '../format.ts'
import ToggleSwitch from './ToggleSwitch.vue'

const { catalog } = defineProps<{ catalog: CatalogView }>()
const policy = defineModel<Policy>({ required: true })
const set = (patch: Partial<Policy>) => { policy.value = { ...policy.value, ...patch } }
const follow = computed({ get: () => policy.value.auto_update, set: (on) => set({ auto_update: on }) })
const reset = computed({ get: () => policy.value.on_schema_conflict === 'reset', set: (on) => set({ on_schema_conflict: on ? 'reset' : 'ask' }) })
const idle = computed({
  get: () => goDuration(policy.value.idle_stop_after) / 3_600_000,
  set: (hours: number | '') => set({ idle_stop_after: `${hours || 0}h` }),
})
const seed = computed({ get: () => (policy.value.seed === 'none' ? '' : policy.value.seed), set: (seed) => set({ seed: seed.trim() || 'none' }) })
const seeds = computed(() => Object.values(catalog.components).some((d) => d.stage === 'seed'))
</script>

<template>
  <fieldset class="min-w-0">
    <legend class="label mb-1.5">Updates and data</legend>
    <div class="card divided">
      <ToggleSwitch v-model="follow" class="min-h-11 w-full flex-row-reverse justify-between gap-3 px-3.5"><span class="text-ui text-zinc-900 dark:text-zinc-100">Follow new commits on the branches</span></ToggleSwitch>
      <ToggleSwitch v-model="reset" class="min-h-11 w-full flex-row-reverse justify-between gap-3 px-3.5 py-2"><span class="text-ui text-zinc-900 dark:text-zinc-100">Reset the data without asking when migrations no longer match</span></ToggleSwitch>
      <div class="flex min-h-11 items-center justify-between gap-3 py-1.5 pr-2 pl-3.5">
        <label for="idle" class="text-ui">Stop after idle hours <span id="idle-hint" class="hint block">0 keeps it running</span></label>
        <input id="idle" v-model.number="idle" class="field field-small w-20" type="number" min="0" step="0.5" inputmode="decimal" aria-describedby="idle-hint">
      </div>
      <div v-if="seeds" class="flex min-h-11 items-center justify-between gap-3 py-1.5 pr-2 pl-3.5">
        <label for="seed" class="text-ui">Seed set <span id="seed-hint" class="hint block">Loaded after the next data reset</span></label>
        <input id="seed" v-model="seed" class="field field-small w-32" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="none" aria-describedby="seed-hint">
      </div>
    </div>
  </fieldset>
</template>
