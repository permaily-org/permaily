import { createHash, randomBytes } from 'node:crypto'
import { createServer, type Server } from 'node:http'
import { type AddressInfo, connect, type Socket } from 'node:net'
import { connect as tlsConnect } from 'node:tls'
import {
  type APIRequestContext,
  type BrowserContext,
  expect,
  type Page,
  request,
  type TestInfo,
} from '@playwright/test'

/*
  The world of the tests against a dev enclave (enclave.sh): the enclave's own routes, the operator's token, its outbox,
  its SMTP, and a vendor on another site. Everything is made up; every address is under example.org.
*/

export const enclavePort = Number(process.env.E2E_ENCLAVE_PORT ?? 18443)
export const appOrigin = `https://app.permaily.localhost:${enclavePort}`
export const apiOrigin = `https://api.permaily.localhost:${enclavePort}`
export const mcpResource = `https://mcp.permaily.localhost:${enclavePort}/mcp`
export const apiResource = `${apiOrigin}/v1`
/** The operator's token: enclave.sh gives the enclave its SHA-256. */
const operatorToken = 'web-e2e-operator'
/** Claude Code's client, on the verified list; the played vendors serve its document (web/tests/e2e/vendor). */
export const claudeCode = 'https://claude.ai/oauth/claude-code-client-metadata'

/** A new address for this test, in this browser: every test has accounts of its own. */
export function addressFor(info: TestInfo, who: string): string {
  return `${who}-${info.project.name}-${randomBytes(4).toString('hex')}@example.org`
}

let operatorContext: Promise<APIRequestContext> | null = null
function operator(): Promise<APIRequestContext> {
  operatorContext ??= request.newContext({
    baseURL: apiOrigin,
    ignoreHTTPSErrors: true,
    extraHTTPHeaders: { Authorization: `Bearer ${operatorToken}` },
  })
  return operatorContext
}

export async function invitation(): Promise<string> {
  const res = await (await operator()).post('/v1/admin/invitations', { data: { count: 1 } })
  expect(res.status()).toBe(200)
  return ((await res.json()) as { invitations: string[] }).invitations[0]
}

/**
 * Gives the model a key, as the operator does (PUT /v1/admin/model-key): dev mode's model is decidetest's fake, which
 * never reaches OpenAI, and mail leaves to a vendor only once it is on.
 */
export async function modelOn(): Promise<void> {
  const modelKey = 'sk-proj-test-playedmodel'
  const res = await (await operator()).put('/v1/admin/model-key', { data: { key: modelKey } })
  expect(res.status(), await res.text()).toBe(200)
}

type Sent = { To: string; Subject: string; Text: string }

async function outbox(): Promise<Sent[]> {
  const ctx = await request.newContext({ baseURL: appOrigin, ignoreHTTPSErrors: true })
  try {
    return (await (await ctx.get('/dev/outbox')).json()) as Sent[]
  } finally {
    await ctx.dispose()
  }
}

const codeOf = (m: Sent) => /\n {4}(\d{6})\n/.exec(m.Text)?.[1]

/** The code of the newest message to the address with the subject that names attempt, once it is there. */
export async function outboxCode(to: string, subject: string, attempt = ''): Promise<string> {
  for (let i = 0; i < 100; i++) {
    const found = (await outbox())
      .reverse()
      .find((m) => m.To === to && m.Subject === subject && m.Text.includes(attempt))
    const code = found && codeOf(found)
    if (code) return code
    await new Promise((resolve) => setTimeout(resolve, 100))
  }
  throw new Error(`no message "${subject}"`)
}

/**
 * The code of the message to the address with the subject that act makes the enclave send: one whose code no earlier
 * message to it had.
 */
export async function codeSentBy(
  to: string,
  subject: string,
  act: () => Promise<unknown>,
): Promise<string> {
  const mine = (sent: Sent[]) =>
    sent.filter((m) => m.To === to && m.Subject === subject).map(codeOf)
  const before = new Set(mine(await outbox()))
  await act()
  for (let i = 0; i < 100; i++) {
    const code = mine(await outbox()).find((c) => c && !before.has(c))
    if (code) return code
    await new Promise((resolve) => setTimeout(resolve, 100))
  }
  throw new Error(`no new message "${subject}"`)
}

export const signInSubject = 'Sign in to Permaily'
export const confirmSubject = 'Confirm it is you on Permaily'

/** The version of the terms in force, as dev mode answers it. */
export async function termsVersion(): Promise<string> {
  const ctx = await request.newContext({ baseURL: appOrigin, ignoreHTTPSErrors: true })
  try {
    return (await (await ctx.get('/dev/terms')).text()).trim()
  } finally {
    await ctx.dispose()
  }
}

/**
 * The app's own API, as the app calls it: from its origin, with the browser context's cookies (`context.request`
 * shares them), so what it signs in is signed in in the browser's pages too.
 */
type Method = 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE'

export class AppApi {
  constructor(private readonly context: BrowserContext | { request: APIRequestContext }) {}

  private async call(method: Method, path: string, data?: unknown) {
    const res = await this.context.request.fetch(`${appOrigin}${path}`, {
      method,
      headers: method === 'GET' ? {} : { Origin: appOrigin },
      ...(data === undefined ? {} : { data }),
    })
    const text = await res.text()
    return { status: res.status(), body: text ? JSON.parse(text) : undefined }
  }

  /** A GET's body as the server wrote it. */
  async text(path: string): Promise<string> {
    const res = await this.context.request.get(`${appOrigin}${path}`)
    expect(res.status(), path).toBe(200)
    return res.text()
  }

  async ok<T>(method: Method, path: string, data?: unknown): Promise<T> {
    const res = await this.call(method, path, data)
    expect(res.status, `${method} ${path}: ${JSON.stringify(res.body)}`).toBeLessThan(300)
    return res.body as T
  }

  /** Signs a new account up with an invitation, through the browser context: it is signed in afterwards. */
  async signUp(address: string, name?: string): Promise<void> {
    const { attempt } = await this.ok<{ attempt: string }>('POST', '/api/v1/auth/email/start', {
      address,
      invitation: await invitation(),
      terms: await termsVersion(),
    })
    await this.ok('POST', '/api/v1/auth/email/finish', {
      attempt,
      code: await outboxCode(address, signInSubject, attempt),
    })
    if (name) await this.ok('PATCH', '/api/v1/account', { name })
  }

  /** A fresh proof, by the code of the message, as "Confirm it's you" gives it. */
  async confirm(address: string): Promise<void> {
    const { attempt } = await this.ok<{ attempt: string }>(
      'POST',
      '/api/v1/auth/confirm/email/start',
    )
    await this.ok('POST', '/api/v1/auth/confirm/email/finish', {
      attempt,
      code: await outboxCode(address, confirmSubject, attempt),
    })
  }

  async mailbox(label: string): Promise<{ id: string; address: string }> {
    return this.ok('POST', '/api/v1/mailboxes', { label })
  }
}

/** Sends a message to the enclave's SMTP, as another server would: STARTTLS (its certificate is its own), then DATA. */
export async function deliver(raw: string, to: string): Promise<void> {
  let socket: Socket = connect(enclavePort + 1, '127.0.0.1')
  let buffer = ''
  let wake: (() => void) | null = null
  let failed: Error | null = null
  const listen = (s: Socket) => {
    s.on('data', (chunk: Buffer) => {
      buffer += chunk.toString('utf8')
      wake?.()
    })
    s.on('error', (e) => {
      failed = e
      wake?.()
    })
  }
  listen(socket)
  /** Reads one reply (the last line of a multiline one) and checks its code. */
  const reply = async (want: number): Promise<void> => {
    for (;;) {
      const m = /(?:^|\r\n)(\d{3}) [^\r\n]*\r\n/.exec(buffer)
      if (m) {
        buffer = buffer.slice(m.index + m[0].length)
        if (Number(m[1]) !== want) throw new Error(`SMTP said ${m[0].trim()}, want ${want}`)
        return
      }
      if (failed) throw failed
      await new Promise<void>((resolve) => {
        wake = resolve
      })
    }
  }
  const send = (line: string) => socket.write(`${line}\r\n`)
  try {
    await reply(220)
    send('EHLO sender.example.net')
    await reply(250)
    send('STARTTLS')
    await reply(220)
    socket.removeAllListeners('data')
    socket = await new Promise<Socket>((resolve, reject) => {
      const secure = tlsConnect(
        { socket, servername: 'inbox.permaily.localhost', rejectUnauthorized: false },
        () => resolve(secure),
      )
      secure.once('error', reject)
    })
    listen(socket)
    send('EHLO sender.example.net')
    await reply(250)
    send('MAIL FROM:<sender@example.net>')
    await reply(250)
    send(`RCPT TO:<${to}>`)
    await reply(250)
    send('DATA')
    await reply(354)
    const body = raw
      .split(/\r?\n/)
      .map((l) => (l.startsWith('.') ? `.${l}` : l))
      .join('\r\n')
    socket.write(`${body}\r\n.\r\n`)
    await reply(250)
    send('QUIT')
  } finally {
    socket.end()
  }
}

/** A plain message to a mailbox, from a made-up sender. */
export function message(to: string, from: string, subject: string, text: string): string {
  return [
    `From: ${from}`,
    `To: ${to}`,
    `Subject: ${subject}`,
    'Date: Tue, 22 Dec 2026 10:00:00 +0000',
    `Message-ID: <${randomBytes(8).toString('hex')}@example.net>`,
    'MIME-Version: 1.0',
    'Content-Type: text/plain; charset=utf-8',
    '',
    text,
    '',
  ].join('\r\n')
}

/**
 * A vendor on another site (127.0.0.1, while the app is on app.permaily.localhost): a page with a link to the consent
 * screen, and its callback, which records what it got. Its client's document is the played vendors' (claudeCode).
 * The request carries a real PKCE challenge, so the code it gets can be exchanged.
 */
export class Vendor {
  private server: Server | null = null
  readonly callbacks: string[] = []
  origin = ''
  readonly state = `st-${randomBytes(9).toString('base64url')}`
  readonly verifier = randomBytes(32).toString('base64url')

  constructor(
    readonly clientId = claudeCode,
    readonly resource = mcpResource,
  ) {}

  async start(): Promise<void> {
    this.server = createServer((req, res) => {
      const url = new URL(req.url ?? '/', 'http://127.0.0.1')
      if (url.pathname === '/callback') {
        this.callbacks.push(url.search.slice(1))
        res.writeHead(200, { 'Content-Type': 'text/html' })
        res.end('<!doctype html><title>Vendor</title><h1>The vendor got an answer</h1>')
        return
      }
      const to = (url.searchParams.get('to') ?? '')
        .replaceAll('&', '&amp;')
        .replaceAll('"', '&quot;')
      res.writeHead(200, { 'Content-Type': 'text/html' })
      res.end(
        `<!doctype html><title>Vendor</title><a id="connect" href="${to}">Connect Permaily</a>`,
      )
    })
    const server = this.server
    await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
    this.origin = `http://127.0.0.1:${(server.address() as AddressInfo).port}`
  }

  async stop(): Promise<void> {
    await new Promise<void>((resolve) => this.server?.close(() => resolve()))
  }

  get redirectUri(): string {
    return `${this.origin}/callback`
  }

  /** The query string a vendor sends the browser to /oauth/authorize with. */
  query(): string {
    return new URLSearchParams({
      response_type: 'code',
      client_id: this.clientId,
      redirect_uri: this.redirectUri,
      state: this.state,
      code_challenge: createHash('sha256').update(this.verifier).digest('base64url'),
      code_challenge_method: 'S256',
      resource: this.resource,
    }).toString()
  }

  /** Opens the vendor's page and follows its link to the app, a cross-site navigation. Answers its Referer. */
  async connect(page: Page, path = '/oauth/authorize'): Promise<string | undefined> {
    const to = `${appOrigin}${path}?${this.query()}`
    await page.goto(`${this.origin}/?to=${encodeURIComponent(to)}`)
    const [navigation] = await Promise.all([
      page.waitForRequest((r) => r.isNavigationRequest() && new URL(r.url()).pathname === path),
      page.click('#connect'),
    ])
    return (await navigation.allHeaders()).referer
  }

  /** Exchanges the code of the last callback at the token endpoint, as the vendor's own client does. */
  async exchange(): Promise<{ access_token: string }> {
    const got = new URLSearchParams(this.callbacks.at(-1) ?? '')
    const ctx = await request.newContext({ ignoreHTTPSErrors: true })
    try {
      const res = await ctx.post(`${apiOrigin}/oauth/token`, {
        form: {
          grant_type: 'authorization_code',
          code: got.get('code') ?? '',
          code_verifier: this.verifier,
          redirect_uri: this.redirectUri,
          client_id: this.clientId,
          resource: this.resource,
        },
      })
      expect(res.status(), await res.text()).toBe(200)
      return (await res.json()) as { access_token: string }
    } finally {
      await ctx.dispose()
    }
  }
}

/**
 * Gives the browser an authenticator that makes and holds passkeys and says yes when asked: Chromium's virtual
 * authenticator, through the DevTools protocol.
 */
export async function withAuthenticator(page: Page): Promise<void> {
  const cdp = await page.context().newCDPSession(page)
  await cdp.send('WebAuthn.enable', { enableUI: false })
  await cdp.send('WebAuthn.addVirtualAuthenticator', {
    options: {
      protocol: 'ctap2',
      transport: 'internal',
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  })
}

type Request = { id: string; model_notice: string; draft: { mailboxes: string[] } }

/**
 * Makes a connection for the vendor's client without a browser, as the consent screen does it: the request from the
 * query the vendor sent, a preview of a draft that reads the mailbox's mail from 2020, Allow with that preview's
 * snapshot, and the vendor's code exchanged. Answers the vendor's access token.
 */
export async function connectByApi(api: AppApi, vendor: Vendor, mailbox: string): Promise<string> {
  const { request: r } = await api.ok<{ request: Request }>('POST', '/api/v1/oauth/requests', {
    query: vendor.query(),
  })
  const draft = { mailboxes: [mailbox], since: { at: '2020-01-01T00:00:00Z' } }
  const page = await api.ok<{ snapshot: unknown }>(
    'POST',
    `/api/v1/oauth/requests/${r.id}/matches`,
    {
      draft,
      mailbox,
    },
  )
  const { redirect } = await api.ok<{ redirect: string }>(
    'POST',
    `/api/v1/oauth/requests/${r.id}/decision`,
    {
      allow: true,
      draft,
      model_notice: r.model_notice,
      snapshot: page.snapshot,
    },
  )
  vendor.callbacks.push(new URL(redirect).search.slice(1))
  return (await vendor.exchange()).access_token
}

/** A search over the API with the vendor's token, as an app makes one: the enclave writes its receipt. */
export async function vendorSearch(
  token: string,
  body: Record<string, unknown> = {},
): Promise<unknown> {
  const ctx = await request.newContext({ ignoreHTTPSErrors: true })
  try {
    const res = await ctx.post(`${apiResource}/messages/search`, {
      headers: { Authorization: `Bearer ${token}` },
      data: body,
    })
    expect(res.status(), await res.text()).toBe(200)
    return await res.json()
  } finally {
    await ctx.dispose()
  }
}

/** What seedRecord made: the account's address, its mailbox, the subjects of its mail, and the vendor's token. */
export type Seeded = {
  address: string
  mailbox: { id: string; address: string }
  subjects: string[]
  token: string
}

/**
 * A signed-in account with something to show: a mailbox with mail, a connection of Claude Code's to the API that
 * searched it (so the record of what left has links), and a rule of its own.
 */
export async function seedRecord(api: AppApi, address: string, vendor: Vendor): Promise<Seeded> {
  await api.signUp(address, 'Gil')
  const mailbox = await api.mailbox('Personal')
  const subjects = ['Lunch on Friday', 'Your order has shipped', 'Minutes of the garden club']
  for (const [i, subject] of subjects.entries()) {
    await deliver(
      message(
        mailbox.address,
        `Carol Example <carol${i}@example.net>`,
        subject,
        `Hello, about ${subject}.`,
      ),
      mailbox.address,
    )
  }
  await modelOn()
  const token = await connectByApi(api, vendor, mailbox.id)
  for (let i = 0; i < 3; i++) await vendorSearch(token, { limit: 25 })
  return { address, mailbox, subjects, token }
}

/** Every page of the account's export, as the server answers them, one a line: what "Download for checking" saves. */
export async function exportLines(api: AppApi): Promise<string[]> {
  const lines: string[] = []
  let before = ''
  for (;;) {
    const text = await api.text(`/api/v1/receipts/export${before}`)
    lines.push(text.endsWith('\n') ? text : `${text}\n`)
    const page = JSON.parse(text) as { done?: boolean; next: { n: number; index: number } }
    if (page.done) return lines
    before = `?before=${page.next.n}.${page.next.index}`
  }
}

/**
 * Answers the next request to `path` with a refusal, as the server would, and lets every later one through to the
 * enclave: for what a dev enclave cannot be brought to answer in a test's time (a proof older than ten minutes, an
 * account with 64 connections).
 */
export async function refuseOnce(
  page: Page,
  path: RegExp,
  status: number,
  code: string,
): Promise<void> {
  await page.route(
    (url) => path.test(url.pathname),
    (route) =>
      route.fulfill({
        status,
        contentType: 'application/json',
        body: JSON.stringify({ error: { code, message: 'played by the test' } }),
      }),
    { times: 1 },
  )
}

/**
 * Plays a session whose proof is older than ten minutes, which a dev enclave cannot be brought to in a test's time (its
 * clock moves only from Go's tests): the next request to `path` is refused with confirmation_needed, as the server
 * refuses it then, and the next answer of the ways to confirm (GET /api/v1/auth/confirm) is the enclave's without
 * its confirmed_until. The proof the person then gives, and the request run again, are the enclave's.
 */
export async function olderProof(page: Page, path: RegExp): Promise<void> {
  await refuseOnce(page, path, 403, 'confirmation_needed')
  await page.route(
    (url) => url.pathname === '/api/v1/auth/confirm',
    async (route) => {
      const res = await route.fetch()
      const { confirmed_until: _, ...ways } = (await res.json()) as Record<string, unknown>
      await route.fulfill({ response: res, json: ways })
    },
    { times: 1 },
  )
}
