import { afterAll, beforeAll, describe, expect, test } from 'bun:test'
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

// scripts/root-certificates.sh in a repository of its own, with a fake go that
// serves two versions of the module, a fake nix that refuses the hash it is
// given and says another, and a fake gh.

const MODULE = 'golang.org/x/crypto/x509roots/fallback'
const HASH = `sha256-${'b'.repeat(43)}=`
let dir: string

type Root = { cn: string; sha: string; after?: string }
const A = { cn: 'CN=Alpha Root,O=Alpha, Inc.,C=US', sha: 'aa'.repeat(32) }
const B = { cn: 'CN=Beta Root,O=Beta,C=NO', sha: 'bb'.repeat(32) }
const C = { cn: 'CN=Gamma Root,O=Gamma,C=ES', sha: 'cc'.repeat(32) }

const bundle = (roots: Root[]) => `package bundle

var unparsedCertificates = []unparsedCertificate{
${roots
  .map(
    (r, i) => `\t{
\t\tcn: "${r.cn}",
\t\tsha256Hash: "${r.sha}",
\t\tcertStartOff: ${i},
${r.after ? `\t\tdistrustAfter: "${r.after}",\n` : ''}\t},
`,
  )
  .join('')}}
`

beforeAll(() => {
  dir = mkdtempSync(join(tmpdir(), 'root-certificates-'))
  const bin = join(dir, 'bin')
  mkdirSync(bin)
  const fake = (name: string, body: string) =>
    writeFileSync(join(bin, name), `#!/usr/bin/env bash\n${body}`, { mode: 0o755 })
  fake(
    'go',
    `case "$1 $2" in
  "list -m") echo v1-old ;;
  "mod download")
    case $4 in *@v1-old) v=v1-old ;; *@latest) v=v2-new ;; esac
    printf '{"Version":"%s","Dir":"%s"}\\n' "$v" "$FAKE/$v" ;;
  "get ${MODULE}@v2-new")
    sed -i 's#${MODULE} v1-old#${MODULE} v2-new#' go.mod; echo new >> go.sum
    [[ ! -e $FAKE/moves-more ]] || sed -i 's#x/net v1#x/net v2#' go.mod ;;
  "mod tidy") ;;
  *) echo "unexpected go $*" >&2; exit 2 ;;
esac
`,
  )
  fake(
    'nix',
    `echo "error: hash mismatch in fixed-output derivation" >&2
echo "         specified: $(sed -n 's/.*vendorHash = "\\(.*\\)".*/\\1/p' nix/go.nix)" >&2
[[ -e $FAKE/nix-silent ]] || echo "            got:    ${HASH}" >&2
exit 1
`,
  )
  fake('gh', 'echo "$*" >> "$FAKE/gh"\n[[ "$1 $2" != "pr create" ]] || echo https://pr.example/1\n')
})
afterAll(() => rmSync(dir, { recursive: true, force: true }))

let n = 0
async function run(next: Root[], flags: string[] = []) {
  const root = join(dir, `run-${n++}`)
  const repo = join(root, 'repo')
  const env = {
    PATH: `${join(dir, 'bin')}:${process.env.PATH ?? ''}`,
    HOME: root,
    FAKE: root,
    GIT_CONFIG_NOSYSTEM: '1',
  }
  mkdirSync(join(repo, 'scripts'), { recursive: true })
  mkdirSync(join(repo, 'nix'))
  for (const [version, roots] of [
    ['v1-old', [A, B]],
    ['v2-new', next],
  ] as const) {
    mkdirSync(join(root, version, 'bundle'), { recursive: true })
    writeFileSync(join(root, version, 'bundle', 'bundle.go'), bundle(roots as Root[]))
  }
  for (const f of flags) writeFileSync(join(root, f), '')
  for (const f of ['root-certificates.sh', 'nix-hashes.sh'])
    copyFileSync(join(import.meta.dir, f), join(repo, 'scripts', f))
  writeFileSync(join(repo, 'go.mod'), `require (\n\t${MODULE} v1-old\n\tgolang.org/x/net v1\n)\n`)
  writeFileSync(join(repo, 'go.sum'), 'old\n')
  writeFileSync(join(repo, 'nix/go.nix'), `    vendorHash = "sha256-${'a'.repeat(43)}=";\n`)
  const git = (...args: string[]) =>
    Bun.spawnSync(['git', '-c', 'user.name=t', '-c', 'user.email=t@t', ...args], { cwd: repo, env })
  git('init', '-q')
  git('add', '-A')
  git('commit', '-qm', 'start')
  const child = Bun.spawn(['bash', join(repo, 'scripts/root-certificates.sh')], {
    env,
    stdout: 'pipe',
    stderr: 'pipe',
  })
  const [out, err, exit] = await Promise.all([
    new Response(child.stdout).text(),
    new Response(child.stderr).text(),
    child.exited,
  ])
  const changed = git('diff', '--name-only').stdout.toString().trim()
  const read = (f: string) => readFileSync(join(repo, f), 'utf8')
  return { out, err, exit, changed, read, gh: existsSync(join(root, 'gh')) }
}

describe('root-certificates.sh', () => {
  test('a new version with the same contents changes nothing', async () => {
    const r = await run([A, B])
    expect(r.exit).toBe(0)
    expect(r.changed).toBe('')
    expect(r.out).toContain('changes nothing')
  })

  test('a changed list: updates the module and the hash, and names what changed', async () => {
    const r = await run([{ ...A, after: '2026-08-06T07:01:00Z' }, C])
    expect(r.exit).toBe(0)
    expect(r.changed.split('\n')).toEqual(['go.mod', 'go.sum', 'nix/go.nix'])
    expect(r.read('go.mod')).toContain(`${MODULE} v2-new`)
    expect(r.read('nix/go.nix')).toBe(`    vendorHash = "${HASH}";\n`)
    expect(r.out).toContain(`-${B.cn} (bbbbbbbbbbbbbbbb)`)
    expect(r.out).toContain(`+${C.cn} (cccccccccccccccc)`)
    expect(r.out).toContain(
      `+${A.cn} (aaaaaaaaaaaaaaaa, only for certificates issued until 2026-08-06T07:01:00Z)`,
    )
    expect(r.gh).toBe(false)
  })

  test('an update that moves another module fails', async () => {
    const r = await run([A, C], ['moves-more'])
    expect(r.exit).toBe(1)
    expect(r.err).toContain('more than its own line')
  })

  test('Nix says no hash: fails with what Nix said', async () => {
    const r = await run([A, C], ['nix-silent'])
    expect(r.exit).toBe(1)
    expect(r.err).toContain('hash mismatch')
    expect(r.err).toContain('did not say the hash')
  })

  test('a list it cannot read fails, and changes nothing', async () => {
    const r = await run([])
    expect(r.exit).toBe(1)
    expect(r.changed).toBe('')
    expect(r.err).toContain('its format changed')
  })

  test('Dependabot leaves the module to this script', () => {
    const config = readFileSync(join(import.meta.dir, '../.github/dependabot.yml'), 'utf8')
    expect(config).toContain(`- dependency-name: ${MODULE}\n`)
  })
})
