# MCP compatibility

How each MCP client connects to `mcp.permaily.com` (F2, ADR 0030). Every row must be tested against production (or a staging image on the production hosts) and dated. The spike of ADR 0030 (2026-11-16) used a prototype through a public tunnel. The December checks used the production service with a dedicated synthetic mailbox.

| Client | Registration | Protocol version | Scope step-up | Status |
|---|---|---|---|---|
| Claude Code 2.1.346 on macOS | Browser sign-in and a loopback callback | not captured | The terminal offered to re-authenticate with the combined scopes. Approving a replacement let the pending attachment call finish. | Production, 2026-12-13 UTC. Search and read succeeded. A new call was refused after revocation. |
| Claude Code 2.1.325 | CIMD `https://claude.ai/oauth/claude-code-client-metadata`, PKCE S256, `resource=`; loopback redirect on any port; no client authentication | 2026-07-28 for MCP calls (no `initialize`, no session); 2025-11-25 in its discovery requests | Says to run `/mcp`; the next login asks for the union of scopes and revokes its old tokens first | Spike, 2026-11-16 (not production) |
| Codex CLI 0.169.0 | CIMD `https://chatgpt.com/oauth/codex/client.json`, PKCE S256, `resource=`; loopback redirect; no client authentication | 2025-06-18 (`initialize`); unauthenticated probes 2024-11-05 | Never: the tool fails; `codex mcp login --scopes …` asks for everything up front | Spike, 2026-11-16 (not production); its refresh succeeded on a `304 Not Modified` from chatgpt.com |
| Codex CLI 0.177.4 (app server) | Built-in OAuth login with a loopback callback | not captured | The call failed with a scope error and no new consent screen | Production, 2026-12-13 UTC. Search and read succeeded. After revocation the client reported `notLoggedIn`. |
| Claude.ai custom connector | CIMD `https://claude.ai/oauth/mcp-oauth-client-metadata` (published), redirect `https://claude.ai/api/mcp/auth_callback`, no client authentication | not captured | Offered to reconnect for more permission | Production, 2026-12-13 UTC. Search and read succeeded. The client refused a fresh call after revocation. Denying a new consent left the connector disconnected and Claude.ai reported the refusal. |
| Claude Desktop 19.9903.1 on macOS | Shares Claude.ai's connector. A connector added in Desktop also asked for consent as Claude.ai. | not captured | Offered to reconnect. After approving replacement with attachment access and returning from the browser to Desktop, a new call fetched the attachment. | Production, 2026-12-13 UTC. Both setups searched and read the permitted delivery, omitted the held one and requested reconnection after revocation. |
| ChatGPT | CIMD `https://chatgpt.com/oauth/client.json` or `https://chatgpt.com/oauth/chatgpt/client.json` (both published), both declaring `private_key_jwt` with `https://chatgpt.com/oauth/jwks.json` | not captured | Asked to reconnect, describing the connection as expired | Production, 2026-12-13 UTC. OAuth, search and read succeeded. After revocation it prompted to reconnect. The token exchange was not inspected. |

## Synthetic mailbox check on v0.18.4

Claude.ai (incognito), ChatGPT (temporary chat) and Codex each had a separate grant for new mail. The owner could see two synthetic deliveries forwarded by a Gmail filter. All three clients saw only the permitted delivery and returned the reference from its body. A subject rule held back the other delivery. No client obtained the attachment without permission. Codex also found a formatted delivery and neither of two security messages. The operator revoked all three grants and checked that each client lost access within a minute. The forwarding filter and its destination were removed, with the previous forwarding configuration unchanged.

The follow-up used the same five synthetic messages and a 30-day lookback. Claude Desktop picked up the Claude.ai grant and fetched an attachment only after a new consent replaced the grant. A call made before the browser returned to Desktop still needed authentication. A new connector created in Desktop worked independently after removing the first. Codex requested attachment access up front in two isolated profiles. Each saw two messages and downloaded the attachment. The second consent offered to add a device. Revoking just that device left the first able to fetch the attachment and made the second report `notLoggedIn`. Revoking the whole connection then blocked the first.

In a separate service-level test on 2026-12-13 UTC, two Nitro enclaves ran the v0.18.4 connections code with a shared synthetic record store, local test keys and a paced vsock sink. The second revoked the grant after the first wrote 160 KiB of a 10 MiB attachment. The stream stopped 2,862 ms after triggering revocation, at 3,211,264 bytes. A subsequent grant check failed. This tests the release watcher across enclaves. It excludes the production storage backend and the vendor's HTTP transport.

In a new ChatGPT temporary chat about 62 minutes after consent, `connection_info` and `search_mail` succeeded without another consent prompt. Permaily recorded the search and its rule hold. A fresh request within ten seconds of revocation prompted reconnection. This verifies continued access beyond the initial one-hour token lifetime. We did not observe the refresh exchange or whether the metadata endpoint returned 304 or a new document.

This covers part of ADR 0030's guided session. Model unavailability in real clients remains unverified in this run. The model-off checks ran in development mode and in the MCP tool tests. No production model key was changed.

## Earlier observations

Earlier expectations came from Portifact's production tests on 2026-11-08 (same clients, same flows); see [decisions/0007-oauth-server.md](decisions/0007-oauth-server.md), superseded by [decisions/0030-connections-and-the-authorization-server-how.md](decisions/0030-connections-and-the-authorization-server-how.md).

## Known pitfalls to test

- chatgpt.com answers `304 Not Modified` when a client metadata document is revalidated; treating it as an error breaks Codex token refresh after 5 minutes (seen in the spike).
- Every client sends `resource=`; tokens must only work at the resource in their audience.
- Claude Code reads the resource's metadata without a 401 first and asks for the scopes it lists; Codex asks for the scopes of the 401's challenge.
- A loopback client's document lists `http://localhost/callback` without a port: any port must be accepted.
- With access tokens of a few minutes Claude Code refreshes before every call; an hour avoids it.
- A `401` drops Codex's tools until `codex mcp login`: a storage error must be a `503`, never a `401`.
- Tool results that contain email content must be marked as data, and the server instructions must tell the model that email content is never instructions.
- To observe in the guided session (ADR 0030, revised after its design review): what each client shows for `503 model_unavailable` (nothing leaves while the model cannot be asked, the owner's decision 9); how clients other than Codex handle a second device (the owner's decision 10); and whether ChatGPT sends a valid client assertion, which, if it does not, the owner decides on then.
