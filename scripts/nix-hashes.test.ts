import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

// scripts/nix-hashes.sh on a checkout with this repository's nix/go.nix and
// nix/web.nix, with a fake nix that refuses the hash it is given, and what
// keeps a pull request's code away from the app's token in the workflow.

const root = join(import.meta.dir, '..')
const real = {
  go: readFileSync(join(root, 'nix/go.nix'), 'utf8'),
  web: readFileSync(join(root, 'nix/web.nix'), 'utf8'),
}
const HASH = `sha256-${'b'.repeat(42)}+=`
const FAKE = `sha256-${'A'.repeat(43)}=`
const platform = process.arch === 'arm64' ? 'aarch64-linux' : 'x86_64-linux'
let dir: string

beforeAll(() => {
  dir = mkdtempSync(join(tmpdir(), 'nix-hashes-'))
  mkdirSync(join(dir, 'bin'))
  writeFileSync(
    join(dir, 'bin', 'nix'),
    `#!/usr/bin/env bash
echo "$* $(grep -l '${FAKE}' nix/*.nix)" > "$FAKE_LOG"
echo "error: hash mismatch in fixed-output derivation" >&2
[[ -n \${SILENT:-} ]] || echo "            got:    ${HASH}" >&2
exit 1
`,
    { mode: 0o755 },
  )
})
afterAll(() => rmSync(dir, { recursive: true, force: true }))

let n = 0
function checkout() {
  const repo = join(dir, `repo-${n++}`)
  mkdirSync(join(repo, 'nix'), { recursive: true })
  writeFileSync(join(repo, 'nix/go.nix'), real.go)
  writeFileSync(join(repo, 'nix/web.nix'), real.web)
  const read = (f: 'go' | 'web') => readFileSync(join(repo, `nix/${f}.nix`), 'utf8')
  return { repo, read, log: join(repo, 'log') }
}

function run(args: string[], env: Record<string, string> = {}, input = '') {
  const r = Bun.spawnSync(['bash', join(import.meta.dir, 'nix-hashes.sh'), ...args], {
    env: { PATH: `${join(dir, 'bin')}:${process.env.PATH ?? ''}`, ...env },
    stdin: new TextEncoder().encode(input),
  })
  return { exit: r.exitCode, out: r.stdout.toString(), err: r.stderr.toString() }
}

// changed: the lines of b that a does not have.
const changed = (a: string, b: string) => {
  const before = a.split('\n')
  return b.split('\n').filter((l, i) => l !== before[i])
}

describe('nix-hashes.sh compute', () => {
  for (const [what, key, target] of [
    ['go', 'go', 'permaily-verify'],
    ['web', platform, 'web'],
  ] as const) {
    test(`${what}: writes the hash Nix says, and nothing else`, () => {
      const c = checkout()
      const r = run(['compute', what, c.repo], { FAKE_LOG: c.log })
      expect(r.err).toBe('')
      expect(r.out).toBe(`${key} ${HASH}\n`)
      expect(readFileSync(c.log, 'utf8')).toBe(`build .#${target} --no-link nix/${what}.nix\n`)
      const lines = changed(real[what], c.read(what))
      expect(lines).toHaveLength(1)
      expect(lines[0]).toContain(HASH)
      const other = what === 'go' ? 'web' : 'go'
      expect(c.read(other)).toBe(real[other])
    })
  }

  test('Nix says no hash: fails with what Nix said, and leaves the file as it was', () => {
    const c = checkout()
    const r = run(['compute', 'go', c.repo], { FAKE_LOG: c.log, SILENT: '1' })
    expect(r.exit).toBe(1)
    expect(r.err).toContain('hash mismatch')
    expect(r.err).toContain('did not say the hash')
    expect(c.read('go')).toBe(real.go)
  })
})

describe('nix-hashes.sh set', () => {
  test('writes each hash in its place', () => {
    const c = checkout()
    const r = run(['set', c.repo], {}, `go ${HASH}\nx86_64-linux ${HASH}\naarch64-linux ${HASH}\n`)
    expect(r.exit).toBe(0)
    expect(changed(real.go, c.read('go'))).toEqual([`    vendorHash = "${HASH}";`])
    expect(changed(real.web, c.read('web'))).toEqual([
      `      x86_64-linux = "${HASH}";`,
      `      aarch64-linux = "${HASH}";`,
    ])
  })

  for (const [name, line] of [
    ['a key it does not know', `flake ${HASH}`],
    ['no hash', 'go'],
    ['a hash with something else in it', `go ${HASH}";builtins.x`],
    ['a sed command', 'go sha256-#;e id;#'],
    ['a third word', `go ${HASH} x`],
  ]) {
    test(`refuses ${name}`, () => {
      const c = checkout()
      const r = run(['set', c.repo], {}, `${line}\n`)
      expect(r.exit).toBe(1)
      expect(c.read('go')).toBe(real.go)
      expect(c.read('web')).toBe(real.web)
    })
  }

  test('refuses a file that is a link', () => {
    const c = checkout()
    rmSync(join(c.repo, 'nix/go.nix'))
    writeFileSync(join(c.repo, 'elsewhere'), real.go)
    symlinkSync('../elsewhere', join(c.repo, 'nix/go.nix'))
    expect(run(['set', c.repo], {}, `go ${HASH}\n`).exit).toBe(1)
    expect(readFileSync(join(c.repo, 'elsewhere'), 'utf8')).toBe(real.go)
  })
})

describe('the workflow dependabot-hashes', () => {
  const text = readFileSync(join(root, '.github/workflows/dependabot-hashes.yml'), 'utf8')
  // biome-ignore lint/suspicious/noExplicitAny: a workflow, as YAML gives it
  const workflow = Bun.YAML.parse(text) as any
  const json = (v: unknown) => JSON.stringify(v)

  test("only the job that pushes has the app's key, and it runs nothing of the pull request", () => {
    const { push, ...others } = workflow.jobs
    expect(json(others)).not.toContain('secrets.')
    expect(json(push)).toContain('secrets.RELEASE_APP_PRIVATE_KEY')
    const commands = push.steps.map((s: { run?: string }) => s.run ?? '').join('\n')
    expect(commands).not.toMatch(
      /\bcd pr\b|(^|[\s"(])(\.\/)?pr\/scripts|(^|[;&|(])\s*(bun|go|nix|make)\b/m,
    )
    expect(json(push.steps)).not.toContain('install-nix')
  })

  test('the jobs only read, and no checkout keeps a token', () => {
    expect(workflow.permissions).toEqual({ contents: 'read' })
    expect(workflow.jobs.pr.permissions).toEqual({ 'pull-requests': 'read' })
    expect(workflow.jobs.compute.permissions).toBeUndefined()
    expect(workflow.jobs.push.permissions).toBeUndefined()
    for (const job of Object.values(workflow.jobs) as { steps: Record<string, never>[] }[])
      for (const step of job.steps as { uses?: string; with?: Record<string, unknown> }[])
        if (step.uses?.startsWith('actions/checkout@'))
          expect(step.with?.['persist-credentials']).toBe(false)
  })

  test("no step uses a cache, which develop's workflows would read", () => {
    const steps = workflow.jobs.compute.steps as {
      uses?: string
      with?: Record<string, unknown>
    }[]
    const step = (name: string) => steps.find((s) => s.uses?.startsWith(name))
    expect(step('actions/setup-go@')?.with?.cache).toBe(false)
    expect(step('oven-sh/setup-bun@')?.with?.['no-cache']).toBe(true)
    expect(text).not.toContain('actions/cache')
  })
})
