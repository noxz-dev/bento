<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView } from '../api.ts'

/**
 * One compartment per component, always in the same place, so rows can be compared
 * down the page. Filled ones run a branch, the rest run the baseline.
 */
const { branches, catalog } = defineProps<{ branches: Record<string, string>; catalog?: CatalogView }>()
const cells = computed(() => Object.entries(catalog?.components ?? {})
  .filter(([, d]) => d.scope !== 'shared')
  .map(([name, d]) => ({ name, repo: d.repository }))
  .sort((a, b) => a.repo.localeCompare(b.repo) || a.name.localeCompare(b.name)))
const groups = computed(() => {
  const by = new Map<string, string[]>()
  for (const [component, ref] of Object.entries(branches).sort()) by.set(ref, [...(by.get(ref) ?? []), component])
  return [...by]
})
</script>

<template>
  <div class="branches">
    <div v-if="cells.length" class="tray" aria-hidden="true"><i v-for="c in cells" :key="c.name" :class="{ own: c.name in branches }" :title="`${c.name}: ${branches[c.name] ?? 'baseline'}`" /></div>
    <ul>
      <li v-for="[ref, components] in groups" :key="ref" class="clip" :title="`${ref || 'Pinned commit'}: ${components.join(', ')}`">
        <span>{{ ref || 'Pinned commit' }}</span> <span class="secondary">{{ components.join(', ') }}</span>
      </li>
      <li v-if="!groups.length" class="secondary">Baseline only</li>
    </ul>
  </div>
</template>

<style scoped>
.branches { display: grid; grid-template-columns: minmax(0, 1fr); gap: 0.3rem; }
.tray { display: flex; flex-wrap: wrap; gap: 2px; }
.tray i { width: 11px; height: 11px; border-radius: 2.5px; background: var(--color-cell-base); }
.tray i.own { background: var(--color-cell-own); }
</style>
