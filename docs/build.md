# Build

## Outputs

| Command | Output |
|---|---|
| `nix build .#eif` | `permaily.eif`, `pcrs.json`, `SHA256SUMS` (production, Let's Encrypt production) |
| `nix build .#eif-staging` | same, against Let's Encrypt staging |
| `nix build .#permaily-host` | host proxy, linux/arm64 |
| `nix build .#permaily-verify` | verifier for the build machine |
| `nix build .#web` | SPA `dist/` |
| `nix develop` | shell with Go, bun, OpenTofu, AWS CLI, jq |

Supported build systems: `x86_64-linux` and `aarch64-linux`. Without a local Nix, run it in Docker (`nixos/nix`), as `scripts/verify.sh` and `scripts/release-image.sh` do.

## Why the image is reproducible

- **Pinned inputs**: `flake.lock` (nixpkgs, monzo/aws-nitro-util), `vendorHash` for Go modules, fixed-output hashes for `node_modules` (one per build platform, because some npm packages ship native binaries), and the hash of the AWS blobs.
- **Go** binaries are built with the official Go release from go.dev (pinned by hash), not nixpkgs' Go, which patches the standard library to embed `/nix/store` paths that differ per build platform. They are static (`CGO_ENABLED=0`), built with `-trimpath`, no build ID, and cross-compiled by the Go toolchain through `GOARCH=arm64`, which gives identical output regardless of the host architecture.
- **SPA**: Vite output is content-hashed; no source maps or timestamps.
- **Mail templates**: the HTML of the mail is committed in `internal/domain/mail/templates` and embedded with `go:embed`, so the Go build reads files of the repository and runs nothing to make them. `packages/mail` (React Email, its own `bun.lock`) writes them at authoring time, and CI checks they are what it makes (ADR 0025).
- **Image**: AWS prebuilt kernel, init and nsm.ko for aarch64; a flat rootfs with only `/permaily-enclave`; cpio archives with fixed timestamps and ownership; `eif_build` with a fixed build time.

CI builds the image on x86_64 and arm64 runners and fails if any byte differs. Locally, `nix build .#eif --rebuild` checks determinism on one machine.

## Third-party programs in the image

The image contains, unmodified, AWS's kernel and `nsm.ko` (GPL-2.0) and AWS's `init`, which links the GNU C Library (LGPL-2.1) statically. Permaily does not distribute the image ([ADR 0023](decisions/0023-releases-publish-the-measurements-not-the-image.md)): a release publishes its measurements, and whoever needs the image builds it, getting those programs from AWS.

- `nix/aws-blobs.nix` pins the blobs (aws-nitro-enclaves-cli `v1.5.2`, `blobs/aarch64`).
- `nix/aws-blobs.json` is the inventory: each program, where it is in the image, the SHA-256 of its binary, its license, where its source is and how sure that is (`exact`, `aws-stated`, `unavailable`). `scripts/third-party-notices.ts` takes the image's AWS entries from it.
- `bun scripts/image-inventory.ts <permaily.eif>...` checks an image against the inventory: the kernel and every file of the boot ramdisk have the SHA-256 it gives, and nothing in the image is unaccounted for besides Permaily's entry point, environment and root filesystem. CI runs it on the production and staging images it builds.

Updating the AWS blobs means updating `aws-blobs.json` in the same change, with where the new binaries' source is.

TODO: build the kernel, `nsm.ko` and `init` from source in the flake (ADR 0023, option 2), which would let a release publish the image again.

## Updating dependencies

Dependabot's pull requests need nothing by hand: the workflow `dependabot-hashes` works out the Nix hashes and `third-party-notices.md` and pushes them to the pull request, and CI starts again ([ADR 0047](decisions/0047-dependabots-nix-hashes.md)). If it missed one, `gh workflow run dependabot-hashes.yml -f pull_request=<number>`. For an update made by hand, `scripts/nix-hashes.sh compute go` and `compute web` write the hashes into the checkout (`compute web` only this platform's).

- Go: `go get ...`, `go mod tidy`, then update `vendorHash` in `nix/go.nix` (Nix prints the expected hash). The vendored modules are every module a package of the repository builds or tests with, so a module only a package outside the image needs changes `vendorHash` but not the image: what decides PCR0 is what `go list -deps ./cmd/permaily-enclave` links, which `third-party-notices.md` lists.
- Root certificates (`golang.org/x/crypto/x509roots/fallback`, the authorities the enclave accepts when it calls out): the workflow `root-certificates` opens `build: update the enclave's root certificates` in the weeks the list changed, naming the authorities added and removed (`scripts/root-certificates.sh`; without `--pr` it only updates the checkout). Dependabot leaves the module out: it has no versions, and Dependabot fails asking for x/crypto's. Before merging, check that no service the enclave calls has a certificate from an authority that was removed.
- The MCP Go SDK (`github.com/modelcontextprotocol/go-sdk` v1.8.0, ADR 0030) speaks MCP in `internal/mcpapi` and nowhere else (depguard `mcp-sdk-only-in-mcpapi`, `TestV53OnlyMCPAPILinksTheSDK`). It brings `github.com/google/jsonschema-go` (which `internal/mcpapi` also uses for a tool's schema), `github.com/segmentio/encoding` and `github.com/segmentio/asm`, `github.com/yosida95/uritemplate/v3`, `golang.org/x/oauth2` and `golang.org/x/time`, and moves no module the image already links (`x/sys`, `x/sync`, `x/net`, `x/crypto` and `x/text` stay where they were). Until the composition mounts the MCP server (ADR 0030's pull request 9), `cmd/permaily-enclave` does not link it and the image is byte for byte what it was; from then on these modules are in PCR0 and in `third-party-notices.md`. Update it like any Go module, and run `govulncheck ./...` and the MCP tests (V48 to V53) with the new version.
- go-imap (`github.com/emersion/go-imap/v2` v2.0.0-beta.10, ADR 0042) is pinned; the spike's item 7 checked v2.0.0-beta.9: `EXAMINE` for a read-only select, CONDSTORE by `EXAMINE`'s parameter, a body's literal read as a stream. Only `internal/providers/imap` uses its client, behind the wrapped connection, and `imaptest` its server. Until pull request 9 composes the adapter, `cmd/permaily-enclave` does not link it and the image is byte for byte what it was; from then on it is in PCR0 and in `third-party-notices.md` (go-sasl already is, through go-smtp). A new version is pinned only with the adapter's tests and every fuzz target of the `imap` group run against it: at v2.0.0-beta.9 its client spins on a parenthesis in a capability list (also ENABLED's, and one behind a number, as in `* 1 OK [CAPABILITY`), panics on a SEARCH answer holding 0 and stalls on a body sent as a quoted string, which the adapter's preflight and checks refuse (T39). v2.0.0-beta.10 changes only how the decoder and the in-memory server end a line that is too long or holds a refused literal; it still spins on the parenthesis, so every one of those checks stays.
- SPA: `cd web && bun add --exact ...`, then update both hashes in `nix/web.nix`. The x86_64 hash comes from a local build; the aarch64 one from the CI failure message.
- Mail tooling: `cd packages/mail && bun add --exact ...` (versions at least two weeks old), then `bun run build` and `bun run check`. Nothing in Nix depends on it; if the templates change, so does PCR0.
- nixpkgs: `nix flake update`. If the bun version changes, update the `web-unit` and `web-e2e` jobs in `.github/workflows/ci.yml` and regenerate `bun.lock` with that version.

## Local development

```sh
cd web && bun install && bun run build && cd ..
cp -R web/dist/. internal/webui/dist/
go run -tags dev ./cmd/permaily-enclave -port 8443
curl -k --resolve api.permaily.com:8443:127.0.0.1 https://api.permaily.com:8443/
```

Dev mode uses TCP, a self-signed certificate and a fake attester. Its documents never verify against the AWS root.
