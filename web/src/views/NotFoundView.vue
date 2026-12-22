<script setup lang="ts">
import EmptyState from '../components/EmptyState.vue'
</script>

<template>
  <div class="mt-[12vh]">
    <h1 class="sr-only">Page not found</h1>
    <EmptyState title="Page not found">
      This address does not lead anywhere in Bento.
      <template #action><RouterLink to="/environments" class="main-button">Show environments</RouterLink></template>
    </EmptyState>
  </div>
</template>
