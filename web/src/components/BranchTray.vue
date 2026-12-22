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
  <div class="min-w-0 space-y-1">
    <div v-if="cells.length" class="flex flex-wrap gap-[3px]" aria-hidden="true"><i v-for="c in cells" :key="c.name" class="size-2.5 rounded-[3px]" :class="c.name in branches ? 'bg-accent-500 dark:bg-accent-400' : 'bg-zinc-200 dark:bg-zinc-700'" :title="`${c.name}: ${branches[c.name] ?? 'baseline'}`" /></div>
    <ul>
      <li v-for="[ref, components] in groups" :key="ref" class="truncate" :title="`${ref || 'Pinned commit'}: ${components.join(', ')}`">
        {{ ref || 'Pinned commit' }} <span class="quiet text-xs">{{ components.join(', ') }}</span>
      </li>
      <li v-if="!groups.length" class="quiet">Baseline only</li>
    </ul>
  </div>
</template>
