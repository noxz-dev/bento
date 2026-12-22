<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView, Mode } from '../api.ts'
import SegmentedControl from './SegmentedControl.vue'

const { catalog } = defineProps<{ catalog: CatalogView }>()
/** Dependency or shared service -> mode. Missing means shared. */
const modes = defineModel<Record<string, Mode>>({ required: true })
const rows = computed(() => [
  ...Object.entries(catalog.dependencies).filter(([, d]) => d.modes.includes('dedicated')).map(([name]) => name),
  ...Object.entries(catalog.components).filter(([, d]) => d.scope === 'shared').map(([name]) => name),
].sort())
const choices: { value: Mode; label: string }[] = [{ value: 'shared', label: 'Shared' }, { value: 'dedicated', label: 'Dedicated' }]
const set = (name: string, mode: Mode) => { modes.value = { ...modes.value, [name]: mode } }
</script>

<template>
  <fieldset v-if="rows.length" class="min-w-0">
    <legend class="label">Databases and shared services</legend>
    <p class="hint mt-1">Shared uses the common server with a database of its own. Dedicated runs a private one and needs more memory.</p>
    <div class="card divided mt-2">
      <div v-for="name in rows" :key="name" class="flex min-h-11 flex-wrap items-center justify-between gap-x-3 gap-y-1.5 py-1.5 pr-1.5 pl-3.5">
        <span class="text-ui wrap-anywhere">{{ name }}</span>
        <SegmentedControl :label="`Mode of ${name}`" :choices="choices" :model-value="modes[name] ?? 'shared'" @update:model-value="set(name, $event)" />
      </div>
    </div>
  </fieldset>
</template>
