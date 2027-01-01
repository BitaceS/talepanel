<script setup lang="ts">
import { Check, Copy, KeyRound, Loader2, Plus, Trash2 } from '@lucide/vue'

// Settings → Security: what the user signs in to SFTP with. SSH public keys
// (recommended) and one generated SFTP password. The account password never
// works for SFTP, so it cannot get around 2FA. The connection details per
// server are on each server's Files tab.

interface SshKey {
  id: string
  name: string
  key_type: string
  fingerprint: string
  created_at: string
  last_used_at?: string | null
}
interface PasswordStatus { set: boolean, set_at?: string | null }

const { t, locale } = useI18n()
const api = useApi()
const emit = defineEmits<{ toast: [msg: string, kind?: 'ok' | 'error'] }>()

const keys = ref<SshKey[]>([])
const password = ref<PasswordStatus>({ set: false })
const loading = ref(true)
const loadError = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const res = await api.get<{ keys: SshKey[], password: PasswordStatus }>('/auth/ssh-keys')
    keys.value = res.keys
    password.value = res.password
  } catch {
    loadError.value = t('settings.security.sftp.loadFailed')
  } finally {
    loading.value = false
  }
}
onMounted(load)

function apiError(err: unknown, fallback: string): string {
  const e = err as { data?: { code?: string } }
  switch (e.data?.code) {
    case 'ssh_key_invalid': return t('settings.security.sftp.errors.invalid')
    case 'ssh_key_name': return t('settings.security.sftp.errors.name')
    case 'ssh_key_exists': return t('settings.security.sftp.errors.exists')
    case 'ssh_key_limit': return t('settings.security.sftp.errors.limit')
  }
  return fallback
}

// ── Add a key ──────────────────────────────────────────────────────────────
const showForm = ref(false)
const form = reactive({ name: '', publicKey: '' })
const formError = ref('')
const saving = ref(false)

function openForm() {
  form.name = ''
  form.publicKey = ''
  formError.value = ''
  showForm.value = true
}

// A pasted key usually ends with a comment such as "me@laptop"; use it as
// the name when none was typed.
watch(() => form.publicKey, (v) => {
  if (form.name) return
  const parts = v.trim().split(/\s+/)
  if (parts.length >= 3) form.name = parts.slice(2).join(' ').slice(0, 64)
})

async function addKey() {
  formError.value = ''
  if (!form.publicKey.trim()) {
    formError.value = t('settings.security.sftp.errors.invalid')
    return
  }
  saving.value = true
  try {
    await api.post('/auth/ssh-keys', {
      name: form.name.trim() || t('settings.security.sftp.defaultName'),
      public_key: form.publicKey.trim(),
    })
    showForm.value = false
    emit('toast', t('settings.security.sftp.keyAdded'))
    await load()
  } catch (err) {
    formError.value = apiError(err, t('settings.security.sftp.errors.addFailed'))
  } finally {
    saving.value = false
  }
}

const busy = ref<string | null>(null)

async function removeKey(k: SshKey) {
  if (!window.confirm(t('settings.security.sftp.removeConfirm', { name: k.name }))) return
  busy.value = k.id
  try {
    await api.delete(`/auth/ssh-keys/${k.id}`)
    keys.value = keys.value.filter(x => x.id !== k.id)
    emit('toast', t('settings.security.sftp.keyRemoved'))
  } catch {
    emit('toast', t('settings.security.sftp.errors.removeFailed'), 'error')
  } finally {
    busy.value = null
  }
}

// ── SFTP password ──────────────────────────────────────────────────────────
const newPassword = ref('')
const copied = ref(false)

async function generatePassword() {
  if (password.value.set && !window.confirm(t('settings.security.sftp.replaceConfirm'))) return
  busy.value = 'password'
  try {
    newPassword.value = (await api.post<{ password: string }>('/auth/sftp-password')).password
    copied.value = false
    password.value = { set: true, set_at: new Date().toISOString() }
  } catch {
    emit('toast', t('settings.security.sftp.errors.passwordFailed'), 'error')
  } finally {
    busy.value = null
  }
}

async function removePassword() {
  if (!window.confirm(t('settings.security.sftp.removePasswordConfirm'))) return
  busy.value = 'password'
  try {
    await api.delete('/auth/sftp-password')
    password.value = { set: false }
    newPassword.value = ''
    emit('toast', t('settings.security.sftp.passwordRemoved'))
  } catch {
    emit('toast', t('settings.security.sftp.errors.passwordFailed'), 'error')
  } finally {
    busy.value = null
  }
}

async function copyPassword() {
  try {
    await navigator.clipboard.writeText(newPassword.value)
    copied.value = true
  } catch {
    emit('toast', t('settings.security.sftp.errors.copyFailed'), 'error')
  }
}

function fmt(iso?: string | null): string {
  return iso ? new Date(iso).toLocaleString(locale.value) : '—'
}

const inputClass = 'w-full bg-tp-surface2 text-tp-text rounded-xl px-3 py-2 text-sm placeholder:text-tp-muted focus:outline-none focus:ring-2 focus:ring-tp-primary/50'
const labelClass = 'block text-[10px] uppercase tracking-widest font-semibold text-tp-outline mb-1'
</script>

<template>
  <section class="bg-tp-surface rounded-xl overflow-hidden" data-testid="sftp-access">
    <div class="px-5 py-4 border-b border-tp-border flex items-start justify-between gap-3">
      <div>
        <h2 class="text-tp-text font-display font-semibold text-sm flex items-center gap-2">
          <KeyRound class="w-4 h-4 text-tp-primary" />
          {{ t('settings.security.sftp.title') }}
        </h2>
        <p class="text-tp-muted text-xs mt-0.5">{{ t('settings.security.sftp.text') }}</p>
      </div>
      <UiButton v-if="!showForm" variant="primary" size="sm" class="shrink-0" @click="openForm">
        <Plus class="w-3.5 h-3.5" /> {{ t('settings.security.sftp.addKey') }}
      </UiButton>
    </div>

    <!-- Add form -->
    <div v-if="showForm" class="p-5 space-y-4 border-b border-tp-border">
      <div>
        <label :class="labelClass" for="sftp-key">{{ t('settings.security.sftp.publicKey') }}</label>
        <textarea id="sftp-key" v-model="form.publicKey" rows="3" spellcheck="false"
          :class="[inputClass, 'font-mono text-xs']" placeholder="ssh-ed25519 AAAAC3Nza… you@computer" />
        <p class="text-tp-muted text-xs mt-1">{{ t('settings.security.sftp.publicKeyHint') }}</p>
      </div>
      <div class="max-w-sm">
        <label :class="labelClass" for="sftp-key-name">{{ t('settings.security.sftp.name') }}</label>
        <input id="sftp-key-name" v-model="form.name" :class="inputClass" maxlength="64"
          :placeholder="t('settings.security.sftp.namePlaceholder')" />
      </div>
      <p v-if="formError" class="text-tp-danger text-xs" role="alert">{{ formError }}</p>
      <div class="flex gap-2">
        <UiButton variant="primary" size="sm" :loading="saving" @click="addKey">{{ t('settings.security.sftp.addKey') }}</UiButton>
        <UiButton variant="secondary" size="sm" @click="showForm = false">{{ t('actions.cancel') }}</UiButton>
      </div>
    </div>

    <div v-if="loading" class="p-8 text-center">
      <Loader2 class="w-5 h-5 text-tp-muted animate-spin mx-auto" />
    </div>
    <p v-else-if="loadError" class="p-5 text-tp-danger text-sm">{{ loadError }}</p>
    <template v-else>
      <!-- Keys -->
      <p v-if="keys.length === 0" class="px-5 py-4 text-tp-muted text-xs">{{ t('settings.security.sftp.noKeys') }}</p>
      <div v-else class="divide-y divide-tp-border">
        <div v-for="k in keys" :key="k.id" class="px-5 py-3 flex items-start justify-between gap-3">
          <div class="min-w-0">
            <p class="text-tp-text text-sm font-medium">
              {{ k.name }}
              <span class="ml-1 text-[11px] text-tp-outline font-mono">{{ k.key_type }}</span>
            </p>
            <p class="text-tp-muted text-xs font-mono break-all">{{ k.fingerprint }}</p>
            <p class="text-tp-muted text-xs mt-0.5">
              {{ t('settings.security.sftp.keyMeta', { created: fmt(k.created_at), used: fmt(k.last_used_at) }) }}
            </p>
          </div>
          <button class="p-1.5 rounded-xl text-tp-danger hover:bg-tp-danger/10 transition-colors shrink-0"
            :title="t('settings.security.sftp.remove')" :aria-label="t('settings.security.sftp.remove')"
            :disabled="busy === k.id" @click="removeKey(k)">
            <Trash2 class="w-3.5 h-3.5" />
          </button>
        </div>
      </div>

      <!-- Password -->
      <div class="px-5 py-4 border-t border-tp-border space-y-3">
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div>
            <p class="text-tp-text text-sm font-medium">{{ t('settings.security.sftp.passwordTitle') }}</p>
            <p class="text-tp-muted text-xs">
              {{ password.set ? t('settings.security.sftp.passwordSet', { date: fmt(password.set_at) }) : t('settings.security.sftp.passwordNone') }}
            </p>
          </div>
          <div class="flex gap-2">
            <UiButton variant="secondary" size="sm" :loading="busy === 'password'" @click="generatePassword">
              {{ password.set ? t('settings.security.sftp.passwordNew') : t('settings.security.sftp.passwordCreate') }}
            </UiButton>
            <UiButton v-if="password.set" variant="secondary" size="sm" :disabled="busy === 'password'" @click="removePassword">
              {{ t('settings.security.sftp.passwordRemove') }}
            </UiButton>
          </div>
        </div>
        <div v-if="newPassword" class="rounded-xl bg-tp-primary/10 p-4 space-y-2" role="status">
          <p class="text-tp-muted text-xs">{{ t('settings.security.sftp.passwordCopyNow') }}</p>
          <div class="flex items-center gap-2">
            <code class="flex-1 min-w-0 break-all bg-tp-surface2 rounded-lg px-3 py-2 text-sm font-mono text-tp-text select-all"
              data-testid="sftp-password">{{ newPassword }}</code>
            <UiButton variant="secondary" size="sm" class="shrink-0" @click="copyPassword">
              <Check v-if="copied" class="w-3.5 h-3.5" /><Copy v-else class="w-3.5 h-3.5" />
              {{ copied ? t('actions.copied') : t('actions.copy') }}
            </UiButton>
          </div>
          <UiButton variant="secondary" size="sm" @click="newPassword = ''">{{ t('auth.recoveryCodes.done') }}</UiButton>
        </div>
      </div>
    </template>
  </section>
</template>
