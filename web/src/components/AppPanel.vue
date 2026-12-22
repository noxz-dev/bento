<script setup lang="ts">
import { useId } from 'vue'

/** A named part of a page: its title and actions, and below them a card. */
defineProps<{ title: string; hint?: string }>()
const id = useId()
</script>

<template>
  <section :aria-labelledby="id" class="flex min-w-0 flex-col">
    <header class="mb-1.5 flex min-h-7 flex-wrap items-center gap-x-2.5 gap-y-0.5 px-1">
      <h2 :id="id" class="text-ui font-semibold">{{ title }}</h2>
      <p v-if="hint" class="hint max-sm:order-last max-sm:w-full">{{ hint }}</p>
      <slot name="head" />
      <div v-if="$slots.actions" class="ml-auto flex min-w-0 items-center gap-1.5"><slot name="actions" /></div>
    </header>
    <div class="card adapt overflow-clip"><slot /></div>
  </section>
</template>
