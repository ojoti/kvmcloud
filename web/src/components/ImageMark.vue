<template>
  <span class="image-mark" aria-hidden="true">
    <svg v-if="logo" viewBox="0 0 24 24" width="29" height="29" :fill="'#' + logo.hex">
      <path :d="logo.path" />
    </svg>
    <PanelsTopLeft v-else-if="windows" :size="28" color="#1474d4" />
    <Disc3 v-else :size="28" color="#627b98" />
  </span>
</template>

<script setup>
import { computed } from 'vue'
import { Disc3, PanelsTopLeft } from 'lucide-vue-next'
import {
  siAlmalinux, siAlpinelinux, siArchlinux, siCentos, siDebian, siFedora, siLinuxmint,
  siOpensuse, siRedhat, siRockylinux, siUbuntu,
} from 'simple-icons'

const props = defineProps({ name: String, windows: Boolean })
const systems = {
  ubuntu: siUbuntu, debian: siDebian, centos: siCentos, rocky: siRockylinux, fedora: siFedora,
  alpine: siAlpinelinux, alma: siAlmalinux, archlinux: siArchlinux, rhel: siRedhat,
  redhat: siRedhat, opensuse: siOpensuse, linuxmint: siLinuxmint,
}
const logo = computed(() => {
  const name = (props.name || '').toLowerCase()
  return Object.entries(systems).find(([os]) => name.includes(os))?.[1]
})
</script>

<style scoped>
.image-mark { width: 34px; height: 34px; display: grid; place-items: center; flex: none; }
</style>
