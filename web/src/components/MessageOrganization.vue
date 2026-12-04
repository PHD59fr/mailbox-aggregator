<script setup lang="ts">
import {t} from '../i18n'
import { computed, ref, watch } from 'vue'
import type { MessageRef } from '../api/reading'
import { messageKey } from '../api/mailSources'
import { useMailOrganization } from '../stores/organization'
import AppIcon from './AppIcon.vue'
const props=defineProps<{reference:MessageRef}>(),emit=defineEmits<{snoozed:[]}>()
const organization=useMailOrganization(),tags=ref(''),until=ref(''),busy=ref(false),error=ref('')
const current=computed(()=>organization.data.entries[messageKey(props.reference)])
watch([()=>messageKey(props.reference),()=>current.value?.tags.join(',')],()=>{tags.value=current.value?.tags.join(', ')||'';until.value='';error.value=''},{immediate:true})
async function save(snooze=false,clear=false){
  if(busy.value)return
  const reference={...props.reference};busy.value=true;error.value=''
  try{
    const patch=snooze?{snoozedUntil:clear?0:new Date(until.value).getTime()}:{tags:tags.value.split(',').map(tag=>tag.trim()).filter(Boolean)}
    if(snooze&&!clear&&(!Number.isFinite(patch.snoozedUntil)||patch.snoozedUntil!<=Date.now()))throw new Error('Choose a future date and time.')
    await organization.set(reference,patch)
    if(snooze&&!clear)emit('snoozed')
  }catch(value){error.value=value instanceof Error?value.message:'Could not save message organization.'}
  finally{busy.value=false}
}
</script>
<template><details class="message-organization"><summary><AppIcon name="tag" :size="16" />{{ t("Tags and snooze") }}<AppIcon name="chevron" :size="14" class="organization-chevron" /></summary><fieldset :disabled="busy||!organization.loaded">
  <label>{{ t("Tags (comma separated)") }}<input v-model="tags" maxlength="780" :placeholder="t('For example: work, invoices')"></label><button type="button" class="secondary" @click="save()">{{ t("Save tags") }}</button>
  <label>{{ t("Hide until") }}<input v-model="until" type="datetime-local"></label><button type="button" class="secondary" :disabled="!until" @click="save(true)">{{ t("Snooze in this application") }}</button>
  <button v-if="current?.snoozedUntil" type="button" class="text-button" @click="save(true,true)">{{ t("Remove snooze") }}</button>
  <p class="quiet">{{ t("Only encrypted references are saved. Messages stay in their provider folders. Snoozed messages return during your session or when you next open the application.") }}</p>
</fieldset><p v-if="error||organization.error" class="error" role="alert">{{t(error||organization.error)}}</p></details></template>

<style scoped>
.message-organization { padding: 0 20px; border-bottom: 1px solid var(--line); }
.message-organization > summary { display: flex; align-items: center; gap: 8px; width: fit-content; min-height: 40px; padding: 6px 0; color: var(--muted); font-size: .78rem; list-style: none; cursor: pointer; }
.message-organization > summary::-webkit-details-marker { display: none; }
.message-organization > summary:hover, .message-organization[open] > summary { color: var(--accent); }
.organization-chevron { transform: rotate(90deg); }
.message-organization[open] .organization-chevron { transform: rotate(-90deg); }
.message-organization fieldset { display: flex; align-items: flex-end; flex-wrap: wrap; gap: 10px 12px; padding: 6px 0 14px; }
.message-organization label { flex: 1 1 150px; min-width: 0; }
.message-organization input { min-width: 0; }
.message-organization .quiet { flex-basis: 100%; margin: 0; }
</style>
