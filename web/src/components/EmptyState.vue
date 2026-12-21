<script setup lang="ts">
defineProps<{ title: string }>()
</script>

<template>
  <div class="empty">
    <p class="strong">{{ title }}</p>
    <p class="secondary"><slot /></p>
    <div v-if="$slots.action" class="row"><slot name="action" /></div>
  </div>
</template>

<style scoped>
.empty { display: grid; gap: 0.35rem; padding: 1.5rem 1rem; max-width: 34rem; }
.row { margin-top: 0.5rem; }
</style>
