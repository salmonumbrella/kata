import type { Page } from '@playwright/test'

import { expect, test, type KataFixture } from './fixtures'

async function openCron(page: Page, kata: KataFixture): Promise<void> {
  await kata.seedCron()
  await kata.launch(page)
  await page
    .getByRole('navigation', { name: 'System views' })
    .getByRole('button', { name: 'Cron' })
    .click()
}

async function openEditor(page: Page, kind: 'job' | 'workflow', row: RegExp) {
  await page.getByRole('row', { name: row }).getByRole('button', { name: 'Edit' }).click()
  const dialog = page.getByRole('dialog', { name: `Edit ${kind}` })
  return {
    dialog,
    name: dialog.getByLabel('Name', { exact: true }),
    definition: dialog.getByLabel('Definition', { exact: true }),
    button: (label: string) => dialog.getByRole('button', { name: label, exact: true }),
  }
}

test('the Cron page lists jobs, runs and workflows from a browser session', async ({
  page,
  kata,
}) => {
  await openCron(page, kata)
  await expect(page).toHaveURL(/view=cron/)
  await expect(page.getByRole('heading', { name: 'Cron' })).toBeVisible()

  const failed = page.getByRole('row', { name: /Nightly check/ })
  await expect(failed).toContainText('failed')
  await expect(failed).toContainText('example-project')
  await expect(page.getByRole('row', { name: /Weekly digest/ })).toContainText('Never ran')

  // A job opens its runs and the address keeps the filter.
  await page.getByRole('button', { name: 'Nightly check' }).click()
  await expect(page).toHaveURL(/cron_tab=runs&cron_job=/)
  await expect(page.getByRole('row', { name: /check_failed/ })).toBeVisible()
  await page.getByRole('button', { name: 'Nightly check' }).click()
  const drawer = page.getByRole('dialog', { name: 'Run detail' })
  await expect(drawer).toContainText('The example check exited with status 2.')
  await expect(drawer).toContainText('example-runner')
  await page.keyboard.press('Escape')

  await page.reload()
  await expect(page.getByRole('radio', { name: 'Runs' })).toHaveAttribute('aria-checked', 'true')

  await page.getByRole('radio', { name: 'Workflows' }).click()
  const workflow = page.getByRole('row', { name: /Release checks/ })
  await expect(workflow).toContainText('example-project')
  await expect(workflow.getByRole('cell').nth(2)).toHaveText('2')
})

test('edits a job and a workflow and keeps exact numbers', async ({ page, kata }) => {
  await openCron(page, kata)

  const job = await openEditor(page, 'job', /Nightly check/)
  await expect(job.button('Save')).toBeDisabled()
  const opened = await job.definition.inputValue()
  await job.definition.fill(
    opened.replace(
      '"adapter": "example-adapter"',
      '"adapter": "example-adapter", "large": 9007199254740993, "ratio": 1.10',
    ),
  )
  await job.name.fill('Morning check')
  await job.button('Save').click()
  await expect(job.dialog).toBeHidden()

  // The second read shows what the daemon stored, not what the dialog held.
  const saved = await openEditor(page, 'job', /Morning check/)
  await expect(saved.definition).toHaveValue(/"large": 9007199254740993,/)
  await expect(saved.definition).toHaveValue(/"ratio": 1\.10\b/)
  await saved.button('Cancel').click()

  await page.getByRole('radio', { name: 'Workflows' }).click()
  const workflow = await openEditor(page, 'workflow', /Release checks/)
  await workflow.definition.fill(
    (await workflow.definition.inputValue()).replace('make test', 'make test-short'),
  )
  await workflow.name.fill('Release gate')
  await workflow.button('Save').click()
  await expect(workflow.dialog).toBeHidden()
  const renamed = await openEditor(page, 'workflow', /Release gate/)
  await expect(renamed.definition).toHaveValue(/make test-short/)
})

test('keeps line breaks in a name field that looks like a one-line input', async ({
  page,
  kata,
}) => {
  await openCron(page, kata)
  const job = await openEditor(page, 'job', /Nightly check/)
  const look = (element: Element) => {
    const style = getComputedStyle(element)
    const box = element.getBoundingClientRect()
    return [style.fontFamily, style.fontSize, style.resize, box.height]
  }
  // The dialog has no input left to compare with, so add one the app styles.
  const input = await job.dialog.evaluate((dialog) => {
    const probe = dialog.appendChild(document.createElement('input'))
    const { fontFamily, fontSize } = getComputedStyle(probe)
    const height = probe.getBoundingClientRect().height
    probe.remove()
    return [fontFamily, fontSize, 'none', height]
  })
  expect(await job.name.evaluate(look)).toEqual(input)

  await job.name.fill('Morning\ncheck')
  await job.button('Save').click()
  await expect(job.dialog).toBeHidden()
  const saved = await openEditor(page, 'job', /Morning\s+check/)
  await expect(saved.name).toHaveValue('Morning\ncheck')
})

test('keeps the draft when the CLI changes the job, then saves over it', async ({ page, kata }) => {
  await openCron(page, kata)
  const job = await openEditor(page, 'job', /Nightly check/)
  const draft = (await job.definition.inputValue()).replace('0 9 * * *', '30 10 * * *')
  await job.definition.fill(draft)

  const listed = JSON.parse(kata.runSyncDiagnostic('bash', 'kata cron job list --json')) as {
    jobs: { uid: string; name: string }[]
  }
  const uid = listed.jobs.find((candidate) => candidate.name === 'Nightly check')!.uid
  kata.runSyncDiagnostic('bash', `kata cron job pause ${uid} --json`)

  await job.button('Save').click()
  await expect(job.dialog.getByRole('alert')).toContainText(
    'This job changed since you opened it. Your draft is kept.',
  )
  await expect(job.definition).toHaveValue(draft)
  await expect(job.dialog.getByLabel('Current definition')).toHaveValue(/"enabled": false/)

  await job.button('Save over newer version').click()
  await expect(job.dialog).toBeHidden()
  const row = page.getByRole('row', { name: /Nightly check/ })
  await expect(row).toContainText('30 10 * * *')
  await expect(row).not.toContainText('Paused')
})

test('keeps the draft when the reply to a save is lost', async ({ page, kata }) => {
  await openCron(page, kata)
  const job = await openEditor(page, 'job', /Nightly check/)
  const draft = (await job.definition.inputValue()).replace('0 9 * * *', '45 11 * * *')
  await job.definition.fill(draft)
  let lost = false
  await page.route('**/api/v1/projects/*/cron/jobs/*', async (route) => {
    if (route.request().method() !== 'PUT' || lost) return route.continue()
    lost = true
    // The daemon takes the write; only its reply never arrives.
    await route.fetch()
    await route.abort()
  })

  await job.button('Save').click()
  await expect(job.dialog.getByRole('alert')).toContainText('The write result is uncertain.')
  await expect(job.definition).toHaveValue(draft)

  // Saving again cannot overwrite: the first save landed and is shown.
  await job.button('Save').click()
  await expect(job.dialog.getByLabel('Current definition')).toHaveValue(/45 11 \* \* \*/)
  await expect(job.definition).toHaveValue(draft)
  await job.button('Save over newer version').click()
  await expect(job.dialog).toBeHidden()
  await expect(page.getByRole('row', { name: /Nightly check/ })).toContainText('45 11 * * *')
})
