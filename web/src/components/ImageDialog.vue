<template>
  <dialog ref="dialog" class="modal" aria-labelledby="image-dialog-title" @cancel.prevent="close">
    <header>
      <h2 id="image-dialog-title">{{ title }}</h2>
      <button type="button" title="关闭" aria-label="关闭" :disabled="busy" @click="close"><X :size="19" /></button>
    </header>
    <slot />
  </dialog>
</template>

<script setup>
import { onMounted, ref } from 'vue'
import { X } from 'lucide-vue-next'

const props = defineProps({ title: String, busy: Boolean })
const emit = defineEmits(['close'])
const dialog = ref()
function close() { if (!props.busy) emit('close') }
onMounted(() => dialog.value.showModal())
</script>

<style scoped>
.modal {
  width: min(520px, calc(100% - 24px)); max-width: none; max-height: calc(100dvh - 32px);
  padding: 20px 22px; color: var(--text); border-radius: 8px; overflow-wrap: anywhere;
}
.modal::backdrop { background: rgba(16,36,63,.36); }
header { display: flex; align-items: center; justify-content: space-between; margin-bottom: 18px; }
h2 { font-size: 17px; margin: 0; }
header button { display: grid; place-items: center; background: transparent; border: 0; cursor: pointer; width: 30px; height: 30px; color: var(--text-2); }
header button:hover { background: var(--panel-3); border-radius: 5px; }
.modal :deep(.form-row) { margin: 0; gap: 14px 12px; }
.modal :deep(label) { display: grid; gap: 6px; width: 100%; min-width: 0; font-size: 13px; color: var(--text-2); }
.modal :deep(input), .modal :deep(select), .modal :deep(textarea) { min-width: 0; width: 100%; border-radius: 6px; }
.modal :deep(.actions) { margin-top: 20px; flex-wrap: wrap; }
.modal :deep(.btn) { display: inline-flex; align-items: center; justify-content: center; gap: 6px; min-height: 35px; }
@media (max-width: 480px) { .modal { padding: 15px; } }
</style>
