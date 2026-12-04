<script setup lang="ts">
import {t} from '../i18n'
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { apiResponse, resourceRevision } from '../api/client'
import { readCollection } from '../api/vaultCollection'
import type { Account, SMTPConfig } from '../api/accounts'
import { useSessionStore } from '../stores/session'

interface ProxyStatus {
  imap_available: boolean
  smtp_available: boolean
  hostname: string
  imap_hostname?: string
  smtp_hostname?: string
  web_url?: string
  imap_port: number
  smtp_port: number
  imap_account_id: string
  smtp_config_id: string
  imap_account_ids?: string[]
  smtp_config_ids?: string[]
  needs_update: boolean
}

const props = defineProps<{ accounts: Account[]; senders: SMTPConfig[] }>()
const session = useSessionStore()
const status = ref<ProxyStatus | null>(null)
const revision = ref('')
const imapEnabled = ref(false)
const smtpEnabled = ref(false)
const accountIDs = ref<string[]>([])
const senderIDs = ref<string[]>([])
const password = ref('')
const reveal = ref(false)
const copying = ref(false)
const copyFeedback = ref('')
const copyFailed = ref(false)
const busy = ref(false)
const loading = ref(false)
const error = ref('')
let generation = 0
const configured = computed(() => !!status.value?.imap_account_id || !!status.value?.smtp_config_id)
const visible = computed(() => status.value?.imap_available || status.value?.smtp_available || configured.value || error.value)
const compatibleMailbox = (account: Account) => !!account.password && !account.oauth && !account.imap_sasl
const compatibleSender = (sender: SMTPConfig) => !!sender.password && !sender.oauth
const compatibleSenders = computed(() => props.senders.filter(compatibleSender))
const proxyLogin = computed(() => session.login || t('Your Mailbox Aggregator login'))
const canSave = computed(() => revision.value && (!imapEnabled.value || accountIDs.value.length) && (!smtpEnabled.value || senderIDs.value.length))

async function load() {
  const request = ++generation
  loading.value = true
  error.value = ''
  try {
    const response = await apiResponse('/proxy', { cache: 'no-store' })
    const value = await response.json() as ProxyStatus
    if (request !== generation || !session.unlocked) return
    status.value = value
    revision.value = resourceRevision(response) || ''
    accountIDs.value = (value.imap_account_ids ?? [value.imap_account_id]).filter(id => props.accounts.some(account => account.id === id))
    senderIDs.value = (value.smtp_config_ids ?? [value.smtp_config_id]).filter(id => props.senders.some(sender => sender.id === id))
    imapEnabled.value = !!value.imap_account_id && value.imap_available
    smtpEnabled.value = !!value.smtp_config_id && value.smtp_available
  } catch (value) {
    if (request === generation && session.unlocked) error.value = value instanceof Error ? value.message : 'Could not load mail client access.'
  } finally {
    if (request === generation) loading.value = false
  }
}

function generatePassword() {
  password.value = Array.from(globalThis.crypto.getRandomValues(new Uint8Array(24)), byte => byte.toString(16).padStart(2, '0')).join('')
  reveal.value = true
}

watch(password, () => { copyFeedback.value = ''; copyFailed.value = false })
watch(() => session.vaultEpoch, () => { password.value = ''; reveal.value = false })
async function copyPassword() {
  if (!password.value || copying.value || !session.unlocked) return
  const value = password.value
  const epoch = session.vaultEpoch
  copying.value = true
  copyFeedback.value = ''
  copyFailed.value = false
  const active = () => session.unlocked && session.vaultEpoch === epoch && password.value === value
  try {
    await globalThis.navigator.clipboard.writeText(value)
    if (active()) copyFeedback.value = 'Password copied.'
  } catch {
    if (active()) { copyFailed.value = true; copyFeedback.value = 'Could not copy the password. Use Show, then select and copy it manually.' }
  } finally { copying.value = false }
}

async function save(disable = false) {
  if (busy.value || !session.unlocked || !revision.value) return
  const userID = session.userID
  const epoch = session.vaultEpoch
  const active = () => session.unlocked && session.userID === userID && session.vaultEpoch === epoch
  busy.value = true
  error.value = ''
  try {
    const body: Record<string, unknown> = { password: password.value }
    if (!disable && imapEnabled.value) {
      const collection = await readCollection<Account>('accounts')
      if (!accountIDs.value.length) throw new Error('Choose a mailbox with a saved IMAP password.')
      body.mailboxes = accountIDs.value.map(id => {
        const account = collection.records[id]
        if (account?.imap_sasl) throw new Error('SCRAM mailboxes are currently available only in the web application. Choose a LOGIN mailbox for external client access.')
        if (account?.oauth) throw new Error('OAuth mailboxes are currently available only in the web application. Choose a password mailbox for external client access.')
        if (!account?.password) throw new Error('Choose a mailbox with a saved IMAP password.')
        return { id: account.id, host: account.imap_host, port: account.imap_port, security: account.imap_security, username: account.imap_username, password: account.password }
      })
      body.accounts_revision = collection.revision
    }
    if (!disable && smtpEnabled.value) {
      const collection = await readCollection<SMTPConfig>('smtp')
      if (!senderIDs.value.length) throw new Error('Choose sender addresses with saved SMTP passwords.')
      const routes = senderIDs.value.map(id => {
        const sender = collection.records[id]
        if (sender?.oauth) throw new Error('OAuth senders are currently available only in the web application. Choose password senders for external client access.')
        if (!sender?.password) throw new Error('Choose sender addresses with saved SMTP passwords.')
        return { id: sender.id, host: sender.host, port: sender.port, security: sender.security, username: sender.username, password: sender.password, sender_email: sender.sender_email || sender.username }
      })
      if (new Set(routes.map(route => route.sender_email.toLowerCase())).size !== routes.length) throw new Error('Choose only one SMTP identity per sending address.')
      body.senders = routes
      body.smtp_revision = collection.revision
    }
    if (!active()) return
    await apiResponse('/proxy', { method: disable ? 'DELETE' : 'PUT', headers: { 'If-Match': revision.value }, ...(disable ? {} : { body: JSON.stringify(body) }) })
    if (!active()) return
    password.value = ''
    reveal.value = false
    session.showNotice(disable || (!imapEnabled.value && !smtpEnabled.value) ? 'Mail client access disabled.' : 'Mail client access saved. Use your proxy password in your mail client.')
    await load()
  } catch (value) {
    if (active()) error.value = value instanceof Error ? value.message : 'Could not save mail client access.'
  } finally {
    busy.value = false
  }
}

watch([() => props.accounts, () => props.senders], () => { if (!busy.value) void load() }, { immediate: true })
onBeforeUnmount(() => { generation++; password.value = ''; status.value = null })
</script>

<template>
  <section v-if="visible" id="mail-clients" class="mail-proxy-settings">
    <h2>{{ t("Mail client access") }}</h2>
    <p>{{ t("Connect Thunderbird, Apple Mail or another mail client through this server.") }}</p>
    <p v-if="loading" class="quiet" role="status">{{ t("Loading client settings…") }}</p>
    <form v-if="status" @submit.prevent="save()">
      <fieldset :disabled="busy || loading" class="proxy-fields">
        <p v-if="!status.imap_available && !status.smtp_available" class="quiet">{{ t("Mail client access is disabled on this server.") }}</p>
        <label v-if="status.imap_available" class="checkbox-option"><input v-model="imapEnabled" type="checkbox">{{ t("Enable IMAP access") }}</label>
        <fieldset v-if="status.imap_available && imapEnabled" class="proxy-choices">
          <legend>{{ t("Receiving mailboxes") }}</legend>
          <label v-for="account in accounts" :key="account.id" class="checkbox-option">
            <input v-model="accountIDs" type="checkbox" :value="account.id" :disabled="!compatibleMailbox(account) && !accountIDs.includes(account.id)">
            <span>{{ account.name }} · {{ account.imap_username }}<small v-if="!compatibleMailbox(account)">{{ t("Requires a saved IMAP login password.") }}</small></span>
          </label>
          <p v-if="!accounts.length" class="quiet">{{ t("Add a mailbox in Settings to receive email.") }}</p>
        </fieldset>
        <label v-if="status.smtp_available" class="checkbox-option"><input v-model="smtpEnabled" type="checkbox">{{ t("Enable SMTP access") }}</label>
        <fieldset v-if="status.smtp_available && smtpEnabled" class="proxy-choices">
          <legend>{{ t("Allowed sending addresses") }}</legend>
          <label v-for="sender in senders" :key="sender.id" class="checkbox-option">
            <input v-model="senderIDs" type="checkbox" :value="sender.id" :disabled="!compatibleSender(sender) && !senderIDs.includes(sender.id)">
            <span>{{ sender.name }} · {{ sender.sender_email || sender.username }}<small v-if="!compatibleSender(sender)">{{ t("Requires a saved SMTP password.") }}</small></span>
          </label>
          <p v-if="status.smtp_config_id === '*' && !status.smtp_config_ids" class="quiet">{{ t("Select the sending addresses to keep enabled the next time you save.") }}</p>
          <button v-if="compatibleSenders.length > 1" type="button" class="text-button" @click="senderIDs = compatibleSenders.map(sender => sender.id)">{{ t("Select all compatible senders") }}</button>
          <p class="quiet">{{ t("Add the selected addresses as sending identities in your mail client. They share the SMTP login. The From address selects the provider.") }}</p>
        </fieldset>
        <div v-if="imapEnabled || smtpEnabled" class="proxy-password">
          <label for="proxy-password">{{ t("Dedicated proxy password") }}<input id="proxy-password" v-model="password" :type="reveal ? 'text' : 'password'" minlength="16" maxlength="1024" autocomplete="new-password" required></label>
          <div class="identity-actions"><button type="button" class="text-button" @click="generatePassword">{{ t("Generate password") }}</button><button type="button" class="text-button" :aria-label="t('Copy proxy password')" :disabled="!password || copying" @click="copyPassword">{{ copying ? t("Copying…") : t("Copy") }}</button><button type="button" class="text-button" @click="reveal = !reveal">{{ reveal ? t("Hide") : t("Show") }}</button></div>
          <p v-if="copyFeedback" :class="copyFailed ? 'error' : 'quiet'" :role="copyFailed ? 'alert' : 'status'">{{ t(copyFeedback) }}</p>
          <p class="quiet">{{ t("Use a separate password of at least 16 characters for both services. Save it in your mail client before saving here; it cannot be displayed again. Enter it again, or choose a new one, whenever you save these settings.") }}</p>
        </div>
        <p v-if="status.needs_update" class="error" role="status">{{ t("Your provider settings changed. Save client access again to use the updated credentials.") }}</p>
        <dl v-if="status.hostname || status.imap_hostname || status.smtp_hostname || status.web_url" class="proxy-connection">
          <template v-if="status.web_url"><dt>{{ t("Webmail") }}</dt><dd><a :href="status.web_url">{{ status.web_url }}</a></dd></template>
          <template v-if="status.imap_available">
            <dt>{{ t("IMAP server") }}</dt><dd>{{ status.imap_hostname || status.hostname }}</dd>
            <dt>{{ t("IMAP port") }}</dt><dd>{{ status.imap_port }} {{ t("/ SSL/TLS") }}</dd>
            <template v-if="imapEnabled && accountIDs.length">
              <dt>{{ t("IMAP usernames") }}</dt>
              <dd>
                <ul class="proxy-logins">
                  <li v-for="id in accountIDs" :key="id"><span>{{ accounts.find(account => account.id === id)?.name }}</span><code dir="ltr">{{ accountIDs.length === 1 ? proxyLogin : `${proxyLogin}/${encodeURIComponent(id)}` }}</code></li>
                </ul>
                <p v-if="accountIDs.length > 1" class="quiet">{{ t("Add one IMAP account per mailbox in your mail client. The first mailbox also accepts your usual login.") }}</p>
              </dd>
            </template>
          </template>
          <template v-if="status.smtp_available"><dt>{{ t("SMTP server") }}</dt><dd>{{ status.smtp_hostname || status.hostname }}</dd><dt>{{ t("SMTP port") }}</dt><dd>{{ status.smtp_port }} {{ t("/ SSL/TLS") }}</dd><dt>{{ t("SMTP username") }}</dt><dd><code dir="ltr">{{ proxyLogin }}</code></dd></template>
          <dt>{{ t("Authentication") }}</dt><dd>{{ t("Normal password / dedicated proxy password") }}</dd>
        </dl>
        <p class="quiet">{{ t("This access works while your web vault is locked or you are signed out. Only the selected provider credentials are copied, encrypted with your proxy password. Disable access below to disconnect clients. After changing a provider identity, save client access again.") }}</p>
        <div class="identity-actions"><button v-if="status.imap_available || status.smtp_available" class="secondary" type="submit" :disabled="!canSave">{{ busy ? t("Saving…") : t("Save client access") }}</button><button v-if="configured" type="button" class="danger-button" :disabled="!revision" @click="save(true)">{{ t("Disable client access") }}</button></div>
      </fieldset>
    </form>
    <p v-if="error" class="error" role="alert">{{ t(error) }} <button v-if="!busy" class="text-button" type="button" @click="load">{{ t("Reload settings") }}</button></p>
  </section>
</template>

<style scoped>
.proxy-fields { border:0;padding:0;margin:0;display:grid;gap:16px;min-width:0; }
.proxy-fields label:not(.checkbox-option) { display:grid;gap:8px; }
.proxy-password { display:grid;gap:8px; }
.proxy-choices { padding:8px 14px; border:1px solid var(--line); border-radius:10px; }
.proxy-choices legend { padding-inline:6px; color:var(--ink); font-size:.85rem; font-weight:600; }
.proxy-choices .checkbox-option { margin:8px 0; overflow-wrap:anywhere; }
.proxy-choices small { display:block; color:var(--muted); }
.proxy-choices .quiet, .proxy-connection .quiet { margin:8px 0 0; }
.proxy-logins { display:grid; gap:8px; padding:0; margin:0; list-style:none; }
.proxy-logins li { display:grid; gap:2px; }
.proxy-connection { display:grid;grid-template-columns:minmax(100px,auto) minmax(0,1fr);gap:8px 20px;font-size:.85rem; }
.proxy-connection dt { color:var(--muted); }
.proxy-connection dd { margin:0;overflow-wrap:anywhere; }
</style>
