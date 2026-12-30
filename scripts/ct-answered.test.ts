import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

// scripts/ct-answered.sh with a fake gh that answers GitHub's API from files
// and applies the script's own --jq filter with jq, and the names it shares
// with the workflow.

const STEP = 'Certificate Transparency answered'
let dir: string

beforeAll(() => {
  dir = mkdtempSync(join(tmpdir(), 'ct-answered-'))
  mkdirSync(join(dir, 'bin'))
  writeFileSync(
    join(dir, 'bin', 'gh'),
    `#!/usr/bin/env bash
[[ $1 == api ]] || exit 2
printf '%s\\n' "$*" >> "$FAKE/calls"
for a in "$@"; do [[ $prev == --jq ]] && filter=$a; prev=$a; done
case "$*" in
  *workflows/verify-production.yml/runs*) f=runs ;;
  */actions/runs/*/jobs*) f=\${2#*/actions/runs/}; f=jobs-\${f%%/*} ;;
esac
[[ -e "$FAKE/$f" ]] || { echo "HTTP 502" >&2; exit 1; }
jq -r "$filter" "$FAKE/$f"
`,
    { mode: 0o755 },
  )
})
afterAll(() => rmSync(dir, { recursive: true, force: true }))

let n = 0
// answered: for each run, newest first, the conclusion of its step (null: it has none).
async function run(answered: (string | null)[] | 'down') {
  const fake = join(dir, `fake-${n++}`)
  mkdirSync(fake)
  if (answered !== 'down') {
    const runs = answered.map((_, i) => ({ id: 100 + i, created_at: `2026-12-30T0${i}:07:40Z` }))
    writeFileSync(join(fake, 'runs'), JSON.stringify({ workflow_runs: runs }))
    answered.forEach((conclusion, i) => {
      const steps = [{ name: 'Verify production', conclusion: 'success' }]
      if (conclusion) steps.push({ name: STEP, conclusion })
      writeFileSync(join(fake, `jobs-${100 + i}`), JSON.stringify({ jobs: [{ steps }] }))
    })
  }
  const child = Bun.spawn(['bash', join(import.meta.dir, 'ct-answered.sh')], {
    env: { PATH: `${join(dir, 'bin')}:${process.env.PATH ?? ''}`, FAKE: fake },
    stdout: 'pipe',
    stderr: 'pipe',
  })
  const [out, exit] = await Promise.all([new Response(child.stdout).text(), child.exited])
  return { out, exit, calls: readFileSync(join(fake, 'calls'), 'utf8') }
}

describe('ct-answered.sh', () => {
  test('a run of the last hours got an answer: passes, and names the newest that did', async () => {
    const r = await run(['skipped', 'success', 'success'])
    expect(r.exit).toBe(0)
    expect(r.out).toContain('::warning::')
    expect(r.out).toContain('2026-12-30T01:07:40Z')
    expect(r.calls).toContain('branch=develop')
    expect(r.calls).toContain('status=success')
    expect(r.calls).toMatch(/created=>=\d{4}-\d\d-\d\dT/)
  })

  test('no run got one, or none has the step, or there is no run: fails', async () => {
    for (const answered of [['skipped', 'skipped'], [null, null], []]) {
      const r = await run(answered)
      expect(r.exit).toBe(1)
      expect(r.out).toContain('::error::')
    }
  })

  test('GitHub does not say: fails', async () => {
    expect((await run('down')).exit).not.toBe(0)
  })

  test('the workflow has the step it looks for, only for a run that got an answer', () => {
    const workflow = readFileSync(
      join(import.meta.dir, '../.github/workflows/verify-production.yml'),
      'utf8',
    )
    expect(workflow).toContain(
      `- name: ${STEP}\n        if: steps.verify.outputs.ct == 'answered'\n`,
    )
    expect(workflow).toContain('0) echo "ct=answered"')
    expect(readFileSync(join(import.meta.dir, 'ct-answered.sh'), 'utf8')).toContain(`"${STEP}"`)
  })
})
