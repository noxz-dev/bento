<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView, Mode } from '../api.ts'

const { catalog } = defineProps<{ catalog: CatalogView; disabled?: boolean }>()
/** Dependency or shared service -> mode. Missing means shared. */
const modes = defineModel<Record<string, Mode>>({ required: true })
const rows = computed(() => [
  ...Object.entries(catalog.dependencies).filter(([, d]) => d.modes.includes('dedicated')).map(([name]) => name),
  ...Object.entries(catalog.components).filter(([, d]) => d.scope === 'shared').map(([name]) => name),
].sort())
const set = (name: string, mode: Mode) => { modes.value = { ...modes.value, [name]: mode } }
</script>

<template>
  <fieldset v-if="rows.length" :disabled="disabled">
    <legend class="label">Databases and shared services</legend>
    <p class="hint">Shared uses the common server with a database of its own. Dedicated runs a private one and needs more memory.</p>
    <div v-for="name in rows" :key="name" class="mode">
      <span class="wrap-any">{{ name }}</span>
      <span class="segments" role="group" :aria-label="`Mode of ${name}`">
        <button v-for="m in (['shared', 'dedicated'] as const)" :key="m" type="button" :aria-pressed="(modes[name] ?? 'shared') === m" @click="set(name, m)">
          {{ m === 'shared' ? 'Shared' : 'Dedicated' }}
        </button>
      </span>
    </div>
  </fieldset>
</template>

<style scoped>
fieldset { margin: 0; padding: 0; border: 0; display: grid; gap: 0.35rem; min-width: 0; }
legend { padding: 0; }
.mode { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 0.25rem 1rem; max-width: 28rem; }
</style>
