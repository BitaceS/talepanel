<script setup lang="ts">
import { Check, ChevronDown, Copy, HardDriveUpload } from '@lucide/vue'

// Files tab: how to reach this server's files with an SFTP client. The node
// reports its SFTP port and host key; the username is the panel username
// plus the first 8 characters of the server ID.

interface SftpInfo {
  available: boolean
  host: string
  port?: number
  username: string
  host_key_fingerprint?: string
  has_keys: boolean
  has_password: boolean
}

const props = defineProps<{ serverId: string }>()
const { t } = useI18n()
const api = useApi()

const info = ref<SftpInfo | null>(null)
const open = ref(false)
const copied = ref('')

async function load() {
  try {
    info.value = (await api.get<{ sftp: SftpInfo }>(`/servers/${props.serverId}/sftp`)).sftp
  } catch {
    info.value = null
  }
}
onMounted(load)
watch(() => props.serverId, load)

// IPv6 addresses need brackets in a URL.
const url = computed(() => {
  const i = info.value
  if (!i?.available) return ''
  const host = i.host.includes(':') ? `[${i.host}]` : i.host
  return `sftp://${encodeURIComponent(i.username)}@${host}:${i.port}`
})

const rows = computed(() => {
  const i = info.value
  if (!i) return []
  return [
    { id: 'host', label: t('server.sftp.host'), value: i.host },
    { id: 'port', label: t('server.sftp.port'), value: String(i.port ?? '') },
    { id: 'username', label: t('server.sftp.username'), value: i.username },
  ]
})

async function copy(id: string, value: string) {
  try {
    await navigator.clipboard.writeText(value)
    copied.value = id
    setTimeout(() => { if (copied.value === id) copied.value = '' }, 1500)
  } catch { /* clipboard unavailable; the value is selectable */ }
}
</script>

<template>
  <div v-if="info?.available" class="bg-tp-surface rounded-xl overflow-hidden" data-testid="sftp-info">
    <button class="w-full flex items-center justify-between gap-3 px-4 py-2.5 text-left hover:bg-tp-surface2/50 transition-colors"
      :aria-expanded="open" @click="open = !open">
      <span class="flex items-center gap-2 text-sm text-tp-text font-medium">
        <HardDriveUpload class="w-4 h-4 text-tp-primary" />
        {{ t('server.sftp.title') }}
        <span class="text-tp-muted text-xs font-normal hidden sm:inline">{{ t('server.sftp.teaser') }}</span>
      </span>
      <ChevronDown class="w-4 h-4 text-tp-muted transition-transform" :class="{ 'rotate-180': open }" />
    </button>
    <div v-if="open" class="px-4 pb-4 pt-1 space-y-3 border-t border-tp-border">
      <dl class="grid grid-cols-1 sm:grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-sm pt-2">
        <template v-for="r in rows" :key="r.id">
          <dt class="text-tp-muted text-xs uppercase tracking-wider self-center">{{ r.label }}</dt>
          <dd class="flex items-center gap-2 min-w-0">
            <code class="min-w-0 break-all font-mono text-tp-text select-all" :data-testid="`sftp-${r.id}`">{{ r.value }}</code>
            <button class="p-1 rounded-lg text-tp-muted hover:text-tp-text hover:bg-tp-surface2 shrink-0"
              :aria-label="t('actions.copy')" :title="t('actions.copy')" @click="copy(r.id, r.value)">
              <Check v-if="copied === r.id" class="w-3.5 h-3.5 text-tp-success" />
              <Copy v-else class="w-3.5 h-3.5" />
            </button>
          </dd>
        </template>
        <template v-if="info.host_key_fingerprint">
          <dt class="text-tp-muted text-xs uppercase tracking-wider self-center">{{ t('server.sftp.hostKey') }}</dt>
          <dd class="font-mono text-xs text-tp-text break-all select-all">{{ info.host_key_fingerprint }}</dd>
        </template>
      </dl>
      <p v-if="info.host_key_fingerprint" class="text-tp-muted text-xs">{{ t('server.sftp.hostKeyHint') }}</p>
      <p class="text-tp-muted text-xs">
        <i18n-t keypath="server.sftp.signIn" tag="span" scope="global">
          <template #settings>
            <NuxtLink to="/settings/security#sftp" class="text-tp-primary hover:underline">{{ t('server.sftp.settingsLink') }}</NuxtLink>
          </template>
        </i18n-t>
      </p>
      <p v-if="!info.has_keys && !info.has_password" class="text-tp-warning text-xs" role="status">
        {{ t('server.sftp.noCredentials') }}
      </p>
      <a :href="url" class="inline-block text-xs text-tp-primary hover:underline font-mono break-all">{{ url }}</a>
    </div>
  </div>
</template>
