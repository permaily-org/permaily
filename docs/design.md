# Design

Visual design of everything people see: the web app on `app.permaily.com`, the public site and the mail the service sends. Screens and routes of the web app: [web.md](web.md).

## Tokens

Colors and font stacks live in `packages/ui/colors.css`, the single source for the web app and the public site. The web app exposes them as Tailwind theme values in `web/src/styles/index.css`, such as `bg-paper`, `text-ink-2` and `bg-highlight`; the site uses the CSS variables directly and adds its own layout and type scale in `site/src/styles/tokens.css`. Tailwind's default colors, type sizes and shadows are switched off, so only the design system's values are available. Colors follow the system's light or dark setting, and `data-theme="light"` or `"dark"` on `<html>` overrides it.

Fonts are Instrument Sans for text and JetBrains Mono for machine facts, both bundled with the app (`@fontsource-variable`), so pages make no requests to font services. Google's sign-in button alone is in Google Sans Medium, which Google's guidelines fix, bundled as a file of its own (see "Providers' marks").

## Design language

- Black means withheld, and the highlight color means shared. Nothing else uses either.
- Monospace is for machine facts, such as addresses, hashes and timestamps.
- Hairline rules instead of cards, 2px corners, and no shadows or gradients.
- The public site has three drawings made of sample mail, on Home: the hero, How it works, and the emblem of the security section (ADR 0032). The two meanings hold inside them: readable on the highlight is shared, and under a bar is withheld.
- No explanatory text on the page. A fact worth keeping but not worth the space goes behind an info icon (`InfoTip`), and only when people may need it.
- Everything a person can click shows the hand cursor, and a disabled control (`disabled` or `aria-disabled="true"`) shows not-allowed; text fields keep the text cursor. One rule says it for the web app and the site, `packages/ui/interaction.css`, with no specificity, so a component that needs another cursor sets it itself. Something clickable gets a proper element or role, never a cursor alone; `scripts/interaction.test.ts` checks the rule.
- Every screen works from a 375px phone up, and nothing scrolls sideways. Below 768px the sidebar becomes a top bar with a drawer, and below 1024px an icon rail. Pages use `pagePadding` from `web/src/lib/styles.ts`. Tables drop their secondary columns before they would overflow, by the width they get rather than the window's, and hide a column in every row so the rest stay aligned.

## The logo

An iceberg in two pieces beside the name: a small tip above a gap, and a large mass below it. It is measured from the name's own letters, in Instrument Sans at weight 600: the flat top of the mass sits on the x-height, the gap is the gap under the dot of the i, and the keel reaches the foot of the y.

- **Where it is.** The headers of the web app (`Logo` in `web/src/components/Logo.tsx`: the sidebar, the top bar and the pages that stand outside the shell) and of the public site and its docs (`site/src/components/Logo.astro`, in `Header.astro`). The mail keeps the name as text (see "Mail").
- **Its size.** The mark is 20px high, which sets the letters at the size the name had as text, so a header keeps its height. It is the drawing made for that size, with the tip, the gap and the mass on whole pixels: don't scale it.
- **Its colour.** The colour of the text around it. On a dark surface the tip alone takes the highlight: the tip is the part that shows, so the colour rule holds. On a light surface the logo is one colour.
- **Its name.** In the web app it is a picture named "Permaily"; on the site the link around it carries the name and the picture is hidden from assistive technology. It is not text, so it does not grow with the text size.
- **The icon.** `favicon.svg` (the drawing made for 16px), `favicon.ico` (16, 32 and 48px) and `apple-touch-icon.png` (180px, a full square with no alpha channel), in `web/public` and `site/public`: an ink tile, the mass in paper and the tip in the highlight. The two folders hold the same bytes.
- **Generated files.** `logo.ts` beside each component and the six icon files are made with the logo, outside this repository. Never edit them by hand, and replace them together. The icon files hold the values `--ink`, `--paper` and `--highlight` had when they were made, so they are made again when one of those changes.

## Mail

The messages the enclave sends (sign-in, codes, notices) look like the app: paper, ink and hairlines, 2px corners, no shadow, a single left-aligned column of 560px at most that works from 320px. The wordmark is text. Each message is a few blocks (ADR 0025): a lead in semibold, paragraphs at 16px, a code, a link, facts and small print in `--ink-2`.

- The code of a sign-in or a confirmation is the reason the message exists: monospace, 40px (34px on a phone), on `--sunken`, on one line that never wraps.
- The link is a button labelled "Sign in", the app's primary button: `--ink` filled, its label in `--paper`, 16px medium, 48px tall, as wide as its label and left-aligned. Ink is the colour of text and turns light in the dark theme, so it is not the black of the bars; neither the bars nor the highlight are used in mail. It stays lighter than the code above it. Under it is the address in full, in monospace at 13px in `--ink-2`, breaking anywhere so it never overflows: text to read or copy, not a second link.
- Facts (when, how, which browser) are rows between hairlines, the label in `--ink-2`; a time is in monospace.
- Fonts are the system stacks the tokens fall back to, and nothing is fetched: mail clients load no web font, and an image would tell the sender the message was opened.
- Light values are inline, so a client that ignores styles shows the light theme; the dark values are in a `prefers-color-scheme` rule for the clients that read it. Every pair is AA in both (the lowest is `--ink-2` on `--paper`, 6.3:1).
- No words beyond the text's but the wordmark and the button's label: no preheader, footer, marketing, illustrations, social links or unsubscribe link.

The components are in `packages/mail`, and the templates they make are in `internal/domain/mail/templates`. Mail clients have no CSS variables, so the values are copied there from `packages/ui/colors.css`, and `scripts/check-design-system.ts` fails on one that is no longer a token's.

## Providers' marks

The one exception to the tokens. A button that signs in with a provider shows the provider's mark in the provider's own colours, and Google's and Facebook's buttons take the colours their guidelines fix ([web.md](web.md), "Each provider's mark"). Those colours are written only in the files directly in `web/src/components/brands/` (`marks.tsx` and `brands.css`): they are not tokens, and nothing else uses them. The marks are the providers' artwork, never redrawn or recoloured, and appear only on the provider's sign-in button. The public site has one such button, "Sign up with Google" on Home ([site.md](site.md), "Sign up and log in"): it draws Google's "G" from a copy of the paths and takes every colour from these same files, so the site writes none. Inside a mark, black and the highlight mean nothing of ours: GitHub's Invertocat is black in the light theme because GitHub asks for it.

## Checks

`scripts/check-design-system.ts` (part of `make check`) fails on raw color values outside `packages/ui/colors.css` and the providers' marks, on a colour in the mail's templates that is not a token's value, (the `.tsx` and `.css` files directly in `web/src/components/brands/`), on em dashes used as punctuation in copy, and in the web app on arbitrary Tailwind values (`p-[13px]`: use a token of `web/src/styles/index.css`) and inline `style={{...}}`. It first runs fixed cases that show the exception lets nothing else through: a colour anywhere else in the app, in a folder below `brands/` or next to it, or in the site still fails. A line containing `design-check-ignore` is skipped.

## F2 wording review (2026-12-12)

The review covered the account, forwarding, inbox, consent, connection, rule and activity flows and the 65 sample messages in `packages/mail/fixtures`. The consent screen explains that revocation cannot recall mail an app already read. Keep that warning. The owner approved the five changes below on 2026-12-13, and they were applied the same day in the web app, the mail the service sends and their tests.

- [x] In the new mailbox notice, replace the claim that only the owner can read mail. Suggested wording is “You can read forwarded mail in Permaily. Apps you authorize can read the messages your rules allow.” Applied 2026-12-13: “Mail forwarded to it is kept in your account. You can read forwarded mail in Permaily. Apps you authorize can read the messages your rules allow.”
- [x] In Accounts, distinguish verification of the sender from confirmation of forwarding. “Google sent this request. Forwarding is still off until you confirm it in Gmail.” Make clear that a verified request can still be unexpected. Applied 2026-12-13: Google “verifies” who sent a request (“Verified by Google”, “Not verified by Google”), the person “confirms” forwarding in Gmail; a verified request adds “A request Google verified can still be one you didn’t expect: confirm it only if you asked Gmail to forward here.”, and the notice of Gmail’s request says the same.
- [x] On the connection page, use “can read” for a permission. Reserve “read” for a recorded access in Activity. Keep the selected mailbox, date range and rule restrictions next to the permission. Applied 2026-12-13: “<name> can read your mail.”, “What it can read”, “Can read”, “Can read less than the connection”, the overview’s “Can read:”, and the notices’ “Can read” fact; the mailboxes, mail since and “Your rules apply first” stay beside it.
- [x] In connection approval and renewal notices, replace “the mail it allows until it ends” and “keeps reading the mail it reads now” with “This app can read mail within the permissions below until the end date, unless you revoke access sooner.” Applied 2026-12-13 to the approval as written; the renewal’s notice lists no permissions, so it says “This app can read mail within the permissions it already had until the new end date, unless you revoke access sooner.”
- [x] In the deletion notice, distinguish removal of the account and mail from the separate retention of integrity records and administrative logs described in the privacy policy. Applied 2026-12-13: “The account will be removed, and the mail in it deleted, on <day>.”, then “Some records are kept apart from the account, as the privacy policy says: integrity records of its changes, which hold no address or mail, for up to ten years, and, if an admin acted on the account, the admin log’s entries that name it, for 400 days.”

## TODO

- [ ] Look at the mail in real clients: Gmail (web, Android, iOS, which invert colours on their own), Apple Mail, Outlook for Windows and Outlook.com. Only Chromium was tried (ADR 0025).

- [x] Replace the arbitrary Tailwind values in the web app (`p-[13px]`, `w-[80px]`, about 100 today) with theme tokens, then make the rule an error. List them with `bun scripts/check-design-system.ts --warnings`. Done 2026-12-24: whole pixels use the spacing scale (`py-2.75` is 11px), and the rest are named in `web/src/styles/index.css` (the layout's measures such as `max-w-page`, grid templates, `rounded-xs`, `leading-button`); the rendered sizes did not change.
- [x] Remove the inline `style={{...}}` uses in the web app (8 today), then make the rule an error. Done 2026-12-24: the last one, the redaction bar's size (`Bar`), is now the attributes of an SVG.
- [ ] Confirm the dark value of `--bar`: the web app used `#65665d` and the site `#3c3d37`; `packages/ui/colors.css` now uses `#65665d` for both.
