import { generateKeyPairSync } from 'node:crypto'
import { expect, test, type APIRequestContext } from '@playwright/test'
import { accessToken, login, openServer, openTab, RUNNING_SERVER, serverByName } from './helpers'

// SFTP in the panel: SSH keys and the SFTP password under Settings →
// Security, and the connection details on a server's Files tab. The SFTP
// protocol itself is tested in the daemon and by hand with OpenSSH.

// An Ed25519 public key in authorized_keys format, made here.
function sshPublicKey(comment: string): string {
  const { publicKey } = generateKeyPairSync('ed25519')
  const raw = publicKey.export({ format: 'der', type: 'spki' }).subarray(-32)
  const str = (b: Buffer) => Buffer.concat([Buffer.from([0, 0, 0, b.length]), b])
  const blob = Buffer.concat([str(Buffer.from('ssh-ed25519')), str(raw)])
  return `ssh-ed25519 ${blob.toString('base64')} ${comment}`
}

async function cleanUp(request: APIRequestContext) {
  const token = await accessToken(request)
  const headers = { Authorization: `Bearer ${token}` }
  const res = await request.get('/api/v1/auth/ssh-keys', { headers })
  for (const k of (await res.json()).keys as { id: string, name: string }[]) {
    if (k.name.startsWith('e2e-')) await request.delete(`/api/v1/auth/ssh-keys/${k.id}`, { headers })
  }
  await request.delete('/api/v1/auth/sftp-password', { headers })
}

test.afterAll(async ({ request }) => {
  await cleanUp(request)
})

test('SSH keys and the SFTP password are managed under Settings → Security', async ({ page, request }) => {
  await cleanUp(request)
  await login(page)
  await page.goto('/settings/security')
  const card = page.getByTestId('sftp-access')
  await expect(card.getByRole('heading', { name: 'SFTP access' })).toBeVisible()

  // A key that is not one is refused with a message.
  await card.getByRole('button', { name: 'Add SSH key' }).click()
  await card.getByLabel('Public key').fill('ssh-rsa not-a-key')
  await card.getByRole('button', { name: 'Add SSH key' }).click()
  await expect(card.getByRole('alert')).toContainText('not a valid SSH public key')

  // A real one; the comment becomes the name.
  await card.getByLabel('Public key').fill(sshPublicKey('e2e-laptop'))
  await expect(card.getByLabel('Name')).toHaveValue('e2e-laptop')
  await card.getByRole('button', { name: 'Add SSH key' }).click()
  await expect(card.getByText('e2e-laptop')).toBeVisible()
  await expect(card.getByText(/^SHA256:/)).toBeVisible()

  // The password is shown once.
  await card.getByRole('button', { name: 'Create password' }).click()
  await expect(card.getByTestId('sftp-password')).toHaveText(/^[A-Za-z0-9]{24}$/)
  await card.getByRole('button', { name: 'Done' }).click()
  await expect(card.getByTestId('sftp-password')).toHaveCount(0)
  await expect(card.getByRole('button', { name: 'New password' })).toBeVisible()

  page.once('dialog', d => d.accept())
  await card.getByRole('button', { name: 'Remove key' }).click()
  await expect(card.getByText('e2e-laptop')).toHaveCount(0)
})

test('the Files tab shows how to connect with SFTP', async ({ page, request }) => {
  const token = await accessToken(request)
  const server = await serverByName(request, token, RUNNING_SERVER)
  const res = await request.get(`/api/v1/servers/${server.id}/sftp`, { headers: { Authorization: `Bearer ${token}` } })
  expect(res.ok()).toBeTruthy()
  const info = (await res.json()).sftp
  test.skip(!info.available, 'the demo node reports no SFTP server')

  await login(page)
  await openServer(page, RUNNING_SERVER)
  await openTab(page, 'Files')
  const box = page.getByTestId('sftp-info')
  await box.getByRole('button', { name: /SFTP/ }).click()
  await expect(box.getByTestId('sftp-username')).toHaveText(`demo-admin.${server.id.slice(0, 8)}`)
  await expect(box.getByTestId('sftp-port')).toHaveText(String(info.port))
  await expect(box.getByText(info.host_key_fingerprint)).toBeVisible()
  await expect(box.getByRole('link', { name: 'Settings → Security' })).toHaveAttribute('href', '/settings/security#sftp')
})
