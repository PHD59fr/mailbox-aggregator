import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import MailProxySettings from './MailProxySettings.vue'
import { apiResponse } from '../api/client'
import { readCollection } from '../api/vaultCollection'
import { useSessionStore } from '../stores/session'

vi.mock('../api/client', async importOriginal => ({ ...await importOriginal<typeof import('../api/client')>(), apiResponse: vi.fn() }))
vi.mock('../api/vaultCollection', () => ({ readCollection: vi.fn() }))

const account = { id: 'inbox', name: 'Work inbox', imap_host: 'imap.example.test', imap_port: 993, imap_security: 'tls' as const, imap_username: 'provider-user', password: 'imap-secret', is_default: true }
const sender = { id: 'sender', name: 'Work sender', host: 'smtp.example.test', port: 587, security: 'starttls' as const, username: 'smtp-user', sender_email: 'work@example.test', password: 'smtp-secret', is_default: true }
const personal = { ...account, id: 'personal', name: 'Personal inbox', is_default: false }
const alias = { ...sender, id: 'alias', name: 'Personal sender', sender_email: 'alias@example.test', is_default: false }
const extra = { ...sender, id: 'extra', name: 'Extra sender', sender_email: 'extra@example.test', is_default: false }
const available = { imap_available: true, smtp_available: true, hostname: 'mail.example.test', imap_port: 993, smtp_port: 465, imap_account_id: '', smtp_config_id: '', needs_update: false }
const response = (value = available, revision = '*') => new Response(JSON.stringify(value), { headers: { ETag: revision } })
const open = () => mount(MailProxySettings, { props: { accounts: [account, personal], senders: [sender, alias, extra] } })

beforeEach(() => {
  vi.resetAllMocks()
  setActivePinia(createPinia())
  useSessionStore().$patch({ authenticated: true, userID: 'alice', login: 'alice@example.test', vmk: new Uint8Array(32) })
  vi.mocked(apiResponse).mockImplementation(async () => response())
})

describe('mail client access settings', () => {
  it('shows separate protocol hostnames and the configured public web URL', async () => {
    vi.mocked(apiResponse).mockResolvedValue(new Response(JSON.stringify({ ...available, imap_hostname: 'imap.public.test', smtp_hostname: 'smtp.public.test', web_url: 'https://webmail.public.test' })))
    const wrapper = open()
    await flushPromises()
    expect(wrapper.text()).toContain('imap.public.test')
    expect(wrapper.text()).toContain('smtp.public.test')
    expect(wrapper.text()).not.toContain('mail.example.test')
    expect(wrapper.get('a[href="https://webmail.public.test"]').text()).toBe('https://webmail.public.test')
    wrapper.unmount()
  })

  it('uses the shared hostname when per-protocol names are absent', async () => {
    const wrapper = open()
    await flushPromises()
    expect(wrapper.text().match(/mail\.example\.test/g)).toHaveLength(2)
    wrapper.unmount()
  })

  it('stays hidden when the server has no enabled proxy', async () => {
    vi.mocked(apiResponse).mockResolvedValue(response({ ...available, imap_available: false, smtp_available: false }))
    const wrapper = open()
    await flushPromises()
    expect(wrapper.find('section').exists()).toBe(false)
    wrapper.unmount()
  })

  it('saves the selected providers with their revisions and a dedicated password', async () => {
    const wrapper = open()
    await flushPromises()
    const checks = wrapper.findAll('input[type="checkbox"]')
    await checks[0]!.setValue(true)
    await checks[1]!.setValue(true)
    await wrapper.get('input[value="inbox"]').setValue(true)
    await wrapper.get('input[value="personal"]').setValue(true)
    await wrapper.get('input[value="sender"]').setValue(true)
    await wrapper.get('input[value="alias"]').setValue(true)
    await wrapper.get('#proxy-primary-inbox').setValue('personal')
    await wrapper.setProps({ accounts: [{ ...account, name: 'Renamed' }, personal] })
    await flushPromises()
    expect(wrapper.get<HTMLInputElement>('input[value="personal"]').element.checked).toBe(true)
    expect(wrapper.get<HTMLSelectElement>('#proxy-primary-inbox').element.value).toBe('personal')
    expect(wrapper.get('.imap-login').text()).toBe('alice@example.test')
    expect(wrapper.text()).not.toContain('alice@example.test/personal')
    await wrapper.get('#proxy-password').setValue('dedicated-client-password-123')
    vi.mocked(readCollection).mockResolvedValueOnce({ records: { [account.id]: account, personal }, revision: 'accounts-revision', save: vi.fn(), assertUnlocked: vi.fn() })
      .mockResolvedValueOnce({ records: { [sender.id]: sender, alias, extra }, revision: 'smtp-revision', save: vi.fn(), assertUnlocked: vi.fn() })
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const put = vi.mocked(apiResponse).mock.calls.find(([, init]) => init?.method === 'PUT')!
    expect(put[0]).toBe('/proxy')
    expect(put[1]?.headers).toEqual({ 'If-Match': '*' })
    const body = JSON.parse(put[1]?.body as string)
    expect(body).toMatchObject({ password: 'dedicated-client-password-123', accounts_revision: 'accounts-revision', smtp_revision: 'smtp-revision' })
    expect(body.mailboxes.map((route: {id:string}) => route.id)).toEqual([personal.id, account.id])
    expect(body.senders.map((route: {id:string}) => route.id)).toEqual([sender.id, alias.id])
    expect(useSessionStore().notice).toContain('Mail client access saved')
    expect(wrapper.text()).toContain('alice@example.test')
    expect(wrapper.text()).not.toContain('imap-secret')
    wrapper.unmount()
  })

  it('generates a strong password and reports stale provider settings', async () => {
    vi.mocked(apiResponse).mockImplementation(async () => response({ ...available, imap_account_id: account.id, needs_update: true }, 'proxy-revision'))
    const wrapper = open()
    await flushPromises()
    expect(wrapper.text()).toContain('Your provider settings changed')
    expect(wrapper.get('#proxy-password').attributes('autocomplete')).toBe('current-password')
    await wrapper.findAll('button').find(button => button.text() === 'Change proxy password')!.trigger('click')
    await wrapper.findAll('button').find(button => button.text() === 'Generate password')!.trigger('click')
    const input = wrapper.get<HTMLInputElement>('#proxy-password')
    expect(input.element.value).toMatch(/^[0-9a-f]{48}$/)
    expect(input.attributes('type')).toBe('text')
    wrapper.unmount()
  })

  it('copies the generated proxy password and resets feedback for a new password', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    const wrapper = open(); await flushPromises()
    await wrapper.findAll('input[type="checkbox"]')[0]!.setValue(true)
    const copy = wrapper.get('[aria-label="Copy proxy password"]')
    expect(copy.attributes('disabled')).toBeDefined()
    await wrapper.findAll('button').find(button => button.text() === 'Generate password')!.trigger('click')
    const password = wrapper.get<HTMLInputElement>('#proxy-password').element.value
    await copy.trigger('click'); await flushPromises()
    expect(writeText).toHaveBeenCalledWith(password)
    expect(wrapper.text()).toContain('Password copied.')
    expect(wrapper.text()).not.toContain(password)
    await wrapper.get('#proxy-password').setValue('a-new-proxy-password')
    expect(wrapper.text()).not.toContain('Password copied.')
    wrapper.unmount()
  })

  it('offers a manual copy fallback when clipboard access is denied', async () => {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: vi.fn().mockRejectedValue(new Error('Permission denied')) } })
    const wrapper = open(); await flushPromises()
    await wrapper.findAll('input[type="checkbox"]')[0]!.setValue(true)
    await wrapper.get('#proxy-password').setValue('a-manually-entered-proxy-password')
    await wrapper.get('[aria-label="Copy proxy password"]').trigger('click'); await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toContain('select and copy it manually')
    expect(wrapper.text()).not.toContain('Permission denied')
    wrapper.unmount()
  })

  it('can enable all sending addresses from the current encrypted profile', async () => {
    const wrapper = open()
    await flushPromises()
    await wrapper.findAll('input[type="checkbox"]')[1]!.setValue(true)
    await wrapper.findAll('button').find(button => button.text() === 'Select all compatible senders')!.trigger('click')
    await wrapper.get('#proxy-password').setValue('dedicated-client-password-123')
    vi.mocked(readCollection).mockResolvedValue({ records: { sender, alias, extra }, revision: 'smtp-revision', save: vi.fn(), assertUnlocked: vi.fn() })
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const put = vi.mocked(apiResponse).mock.calls.find(([, init]) => init?.method === 'PUT')!
    const body = JSON.parse(put[1]?.body as string)
    expect(body.senders.map((route: { sender_email: string }) => route.sender_email)).toEqual(['work@example.test', 'alias@example.test', 'extra@example.test'])
    expect(body.smtp_revision).toBe('smtp-revision')
    expect(body.smtp).toBeUndefined()
    wrapper.unmount()
  })

  it('restores exactly the saved sender subset and mailbox order', async () => {
    const status = { ...available, imap_account_id: personal.id, imap_account_ids: [personal.id, account.id], smtp_config_id: '*', smtp_config_ids: [alias.id] }
    vi.mocked(apiResponse).mockResolvedValue(response(status))
    const wrapper = open()
    await flushPromises()
    expect(wrapper.get('.imap-login').text()).toBe('alice@example.test')
    expect(wrapper.get<HTMLInputElement>('input[value="personal"]').element.checked).toBe(true)
    expect(wrapper.get<HTMLInputElement>('input[value="inbox"]').element.checked).toBe(true)
    expect(wrapper.get<HTMLSelectElement>('#proxy-primary-inbox').element.value).toBe('personal')
    await wrapper.get('input[value="personal"]').setValue(false)
    expect(wrapper.get('.imap-login').text()).toBe('alice@example.test')
    expect(wrapper.get<HTMLInputElement>('input[value="alias"]').element.checked).toBe(true)
    expect(wrapper.get<HTMLInputElement>('input[value="sender"]').element.checked).toBe(false)
    wrapper.unmount()
  })

  it('requires the current password to rotate credentials while a saved protocol is suspended', async () => {
    vi.mocked(apiResponse).mockImplementation(async () => response({
      ...available, imap_available: false, imap_account_id: account.id, smtp_config_id: sender.id,
    }, 'proxy-revision'))
    vi.mocked(readCollection).mockResolvedValue({ records: { sender }, revision: 'smtp-revision', save: vi.fn(), assertUnlocked: vi.fn() })
    const wrapper = open()
    await flushPromises()
    expect(wrapper.text()).toContain('Its saved access will be kept.')
    await wrapper.findAll('button').find(button => button.text() === 'Change proxy password')!.trigger('click')
    await wrapper.get('#proxy-current-password').setValue('existing-proxy-password')
    await wrapper.get('#proxy-password').setValue('replacement-proxy-password')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const put = vi.mocked(apiResponse).mock.calls.find(([, init]) => init?.method === 'PUT')!
    expect(JSON.parse(put[1]?.body as string)).toEqual({
      password: 'replacement-proxy-password', current_password: 'existing-proxy-password', replace_password: true,
      senders: [{ id: sender.id, host: sender.host, port: sender.port, security: sender.security, username: sender.username, password: sender.password, sender_email: sender.sender_email }],
      smtp_revision: 'smtp-revision',
    })
    wrapper.unmount()
  })

  it('can revoke old access even after the server proxy is disabled', async () => {
    vi.mocked(apiResponse).mockImplementation(async () => response({ ...available, imap_available: false, smtp_available: false, imap_account_id: account.id }, 'proxy-revision'))
    const wrapper = open()
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text() === 'Revoke proxy password')!.trigger('click')
    expect(vi.mocked(apiResponse).mock.calls.some(([, init]) => init?.method === 'DELETE')).toBe(false)
    await wrapper.findAll('button').find(button => button.text() === 'Confirm revocation')!.trigger('click')
    await flushPromises()
    expect(apiResponse).toHaveBeenCalledWith('/proxy', { method: 'DELETE', headers: { 'If-Match': 'proxy-revision' } })
    expect(readCollection).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('uses the resource revision when a reverse proxy changes the ETag', async () => {
    vi.mocked(apiResponse).mockImplementation(async () => new Response(JSON.stringify({ ...available, imap_account_id: account.id }), {
      headers: { ETag: 'W/"transport"', 'X-Resource-Revision': '"stored-proxy-revision"' },
    }))
    const wrapper = open()
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text() === 'Revoke proxy password')!.trigger('click')
    expect(vi.mocked(apiResponse).mock.calls.some(([, init]) => init?.method === 'DELETE')).toBe(false)
    await wrapper.findAll('button').find(button => button.text() === 'Confirm revocation')!.trigger('click')
    await flushPromises()
    expect(apiResponse).toHaveBeenCalledWith('/proxy', { method: 'DELETE', headers: { 'If-Match': '"stored-proxy-revision"' } })
    wrapper.unmount()
  })

  it('does not save credentials if the vault locks while reading identities', async () => {
    const wrapper = open()
    await flushPromises()
    await wrapper.get('input[type="checkbox"]').setValue(true)
    await wrapper.get('input[value="inbox"]').setValue(true)
    await wrapper.get('#proxy-password').setValue('dedicated-client-password-123')
    let resolve!: (value: Awaited<ReturnType<typeof readCollection>>) => void
    vi.mocked(readCollection).mockImplementationOnce(() => new Promise(done => { resolve = done }))
    await wrapper.get('form').trigger('submit')
    useSessionStore().lockLocal(false)
    resolve({ records: { [account.id]: account }, revision: 'accounts-revision', save: vi.fn(), assertUnlocked: vi.fn() })
    await flushPromises()
    expect(vi.mocked(apiResponse).mock.calls.some(([, init]) => init?.method === 'PUT')).toBe(false)
    wrapper.unmount()
  })
})
