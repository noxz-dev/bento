<script setup lang="ts">
defineProps<{ title: string }>()
</script>

<template>
  <div class="mx-auto max-w-md px-4 py-10 text-center">
    <p class="text-sm font-medium">{{ title }}</p>
    <p class="hint mt-1 leading-relaxed"><slot /></p>
    <div v-if="$slots.action" class="mt-4 flex flex-wrap justify-center gap-2"><slot name="action" /></div>
  </div>
</template>
