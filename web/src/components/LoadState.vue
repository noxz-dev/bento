<script setup lang="ts" generic="T">
import type { Resource } from '../ui.ts'
import { now } from '../ui.ts'
import { age, sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'

/** Loading, failed and out of date, the same way in every view. */
defineProps<{ of: Resource<T>; what: string }>()
defineSlots<{ default(p: { data: T }): unknown }>()
</script>

<template>
  <div v-if="of.data.value === undefined && of.error.value" class="p-3"><ErrorNotice :error="of.error.value" :retry="of.refresh" /></div>
  <div v-else-if="of.data.value === undefined" class="grid min-h-28 place-content-center px-4 py-10" role="status">
    <div class="after-a-moment grid justify-items-center gap-3"><p class="quiet text-sm">Reading {{ what }}…</p><div class="loading-bar" aria-hidden="true" /></div>
  </div>
  <template v-else>
    <p v-if="of.error.value" class="notice notice-warn m-3" role="status">
      <AppIcon name="alert" />
      <span>{{ sentence(of.error.value.message) }}. This is from {{ age(now - of.at.value) === 'now' ? 'less than a minute' : age(now - of.at.value) }} ago.</span>
    </p>
    <slot :data="of.data.value as T" />
  </template>
</template>
