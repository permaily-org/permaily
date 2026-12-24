import { createHash } from 'node:crypto'
import { readFile } from 'node:fs/promises'
import { type Download, expect, type Page, test } from '@playwright/test'
import {
  AppApi,
  addressFor,
  apiResource,
  claudeCode,
  exportLines,
  seedRecord,
  Vendor,
} from './world.ts'

/*
  The record's downloads (Activity, ADR 0041) in Chromium, Firefox and WebKit, against a dev enclave: the browser saves
  each file through a same-origin <a download> of a Blob (saveFile in src/lib/csv.ts), and a download past 16 MiB in
  parts, then their manifest, last.

  The whole files are the enclave's own record of an account whose connection searched its mail. A record past 16 MiB
  is not one the dev enclave can make in a test's time (a connection makes at most 20 searches a minute, each receipt a
  few kilobytes), so the download in parts reads the enclave's own pages repeated: the export's first page and the
  walk's, each answered again with its links many times over, with a position that moves on, until past the limit.
  What is checked there is the browser's part: every part saved whole, none past the limit, the manifest last.
*/

const limit = 16 * 1024 * 1024

let vendor: Vendor

test.beforeEach(async () => {
  vendor = new Vendor(claudeCode, apiResource)
  await vendor.start()
})

test.afterEach(async () => {
  await vendor.stop()
})

/** The person's local day, as the files are named. */
async function localDay(page: Page): Promise<string> {
  return page.evaluate(() => {
    const d = new Date()
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
  })
}

async function bytesOf(d: Download): Promise<Buffer> {
  const path = await d.path()
  return readFile(path)
}

/** Collects what the page downloads, in order, until `count` files are saved. */
function downloads(page: Page) {
  const saved: Download[] = []
  page.on('download', (d) => saved.push(d))
  return {
    saved,
    async until(count: number) {
      await expect.poll(() => saved.length, { timeout: 60_000 }).toBe(count)
      return saved
    },
  }
}

test('the record downloads whole, for checking and as a spreadsheet', async ({
  page,
  context,
}, info) => {
  const api = new AppApi(context)
  const seeded = await seedRecord(api, addressFor(info, 'gil'), vendor)
  const day = await localDay(page)
  const files = downloads(page)
  await page.goto('/activity')
  await expect(page.getByRole('heading', { level: 1, name: 'Activity' })).toBeVisible()

  await page.getByRole('button', { name: 'Download for checking' }).click()
  const status = page.getByRole('status').filter({ hasText: /^Saved / })
  await expect(status).toHaveText(`Saved permaily-receipts-${day}.jsonl.`)
  const [json] = await files.until(1)
  expect(json.suggestedFilename()).toBe(`permaily-receipts-${day}.jsonl`)
  // The file is the server's pages, byte for byte, one a line.
  expect((await bytesOf(json)).toString('utf8')).toBe((await exportLines(api)).join(''))

  await page.getByRole('button', { name: 'Download as a spreadsheet' }).click()
  await expect(status).toHaveText(`Saved permaily-receipts-${day}.csv.`)
  const [, csv] = await files.until(2)
  expect(csv.suggestedFilename()).toBe(`permaily-receipts-${day}.csv`)
  const text = (await bytesOf(csv)).toString('utf8')
  expect(text.startsWith('\uFEFF"receipt","position","record"')).toBe(true)
  for (const subject of seeded.subjects) expect(text).toContain(`"${subject}"`)
})

/** Answers `path` on the app's host with the enclave's own first page, its links repeated, page after page. */
async function replay(
  page: Page,
  api: AppApi,
  path: string,
  query: string,
  times: number,
  pages: number,
) {
  const first = JSON.parse(await api.text(`${path}${query}`)) as {
    links: unknown[]
    next: { n: number; index: number }
    done?: boolean
  }
  const links = Array.from({ length: times }, () => first.links).flat()
  const served: string[] = []
  await page.route(
    (url) => url.pathname === path,
    async (route) => {
      const before = new URL(route.request().url()).searchParams.get('before')
      const at = before ? 1_000_000 - Number(before.split('.')[0]) : 0
      const line = `${JSON.stringify({
        ...first,
        links,
        next: { n: 1_000_000 - (at + 1), index: 0 },
        done: at + 1 >= pages,
      })}\n`
      served[at] = line
      await route.fulfill({ status: 200, contentType: 'application/json', body: line })
    },
  )
  return served
}

for (const [ext, button, path, query] of [
  ['jsonl', 'Download for checking', '/api/v1/receipts/export', ''],
  ['csv', 'Download as a spreadsheet', '/api/v1/receipts', '?limit=100'],
] as const) {
  test(`a record past 16 MiB downloads ${ext === 'csv' ? 'as a spreadsheet' : 'for checking'} in parts, then the list of them`, async ({
    page,
    context,
  }, info) => {
    test.setTimeout(120_000)
    const api = new AppApi(context)
    await seedRecord(api, addressFor(info, 'hal'), vendor)
    const day = await localDay(page)
    const files = downloads(page)
    await page.goto('/activity')
    // The whole record first: what one page of it makes in this file (the record is one page of the walk).
    await page.getByRole('button', { name: button }).click()
    const [whole] = await files.until(1)
    const header = ext === 'csv' ? '\uFEFF"receipt"'.length + 400 : 0
    const perPage = (await bytesOf(whole)).length - header
    // About 1 MiB of the file a page, and pages enough to pass the limit: two parts.
    const times = Math.max(1, Math.ceil((1024 * 1024) / perPage))
    const served = await replay(page, api, path, query, times, 18)
    files.saved.length = 0
    await page.getByRole('button', { name: button }).click()
    const manifestName = `permaily-receipts-${day}-${ext}-manifest.json`
    const status = page.getByRole('status').filter({ hasText: /^Saved / })
    await expect(status).toHaveText(
      new RegExp(
        `^Saved \\d+ parts and the list of them, ${manifestName.replaceAll('.', '\\.')}\\.$`,
      ),
    )
    // Every part, then the manifest, as the app hands them to the browser. The browser need not start saving them in
    // that order: Chromium starts the small manifest before the 16 MiB part it was handed just before it.
    const count = Number(/^Saved (\d+) parts/.exec((await status.textContent()) ?? '')?.[1])
    const saved = await files.until(count + 1)
    const manifest = saved.find((d) => d.suggestedFilename() === manifestName) as Download
    expect(manifest).toBeDefined()
    const parts = saved
      .filter((d) => d !== manifest)
      .sort((a, b) => a.suggestedFilename().localeCompare(b.suggestedFilename()))
    expect(parts.length).toBeGreaterThanOrEqual(2)
    const list = JSON.parse((await bytesOf(manifest)).toString('utf8')) as {
      complete: boolean
      file: string
      date: string
      parts: Array<{ name: string; bytes: number; sha256: string }>
    }
    expect(list).toMatchObject({ complete: true, file: ext, date: day })
    expect(list.parts.map((p) => p.name)).toEqual(parts.map((d) => d.suggestedFilename()))
    const bodies: Buffer[] = []
    for (const [i, part] of parts.entries()) {
      expect(part.suggestedFilename()).toBe(
        `permaily-receipts-${day}-part-${String(i + 1).padStart(3, '0')}.${ext}`,
      )
      const body = await bytesOf(part)
      bodies.push(body)
      expect(body.length).toBeLessThanOrEqual(limit)
      expect(body.length).toBe(list.parts[i].bytes)
      expect(createHash('sha256').update(body).digest('hex')).toBe(list.parts[i].sha256)
      if (ext === 'csv')
        expect(body.toString('utf8').startsWith('\uFEFF"receipt","position","record"')).toBe(true)
      else expect(body.toString('utf8').endsWith('\n')).toBe(true)
    }
    // The parts joined are every page served, in order, untouched.
    if (ext === 'jsonl') expect(Buffer.concat(bodies).toString('utf8')).toBe(served.join(''))
  })
}
