# Accessibility

Target: WCAG 2.2 AA for the web app and the public site.

## How it is checked

- `site/e2e/a11y.spec.ts`: axe (WCAG 2.0/2.1/2.2 A and AA tags) on every public page, in light and dark themes, on desktop and mobile Chromium, with reduced motion emulated. Any violation fails CI.
- `web/tests/e2e/specs/a11y.spec.ts`: axe (WCAG 2.0/2.1/2.2 A and AA tags) on the web app's main screens as a dev enclave serves them, signed out (sign-in, its code step, sign-up) and signed in with an account that has mail, a connection, a rule and a record (the overview, the inbox, a mailbox, a message, Accounts and a forwarding set-up, connecting a mailbox, Connections, a vendor's overview and a connection, Rules, a new rule and a saved one, Activity with a receipt open, Settings, and the consent screen), in light and dark themes, in Chromium and WebKit at desktop size (the signed-out screens in Firefox too), with reduced motion emulated. Any violation fails CI (`web-e2e`).
- Biome's a11y rules on the web app and the site, as errors. Two lines of the web app suppress one with its reason: the dialog's backdrop click (`Dialog.tsx`, the mouse's Escape) and the info tip's hover (`InfoTip.tsx`, which keeps the tip open under the pointer).
- Before each release, manually: keyboard only, a screen reader (VoiceOver or NVDA), 200% zoom, and reduced motion.
- The message view's frame and the link page, by hand in the same pass (ADR 0026, "Dark theme, height, keyboard, zoom"): Tab goes through the head's controls, into the frame's links in order and out; a screen reader announces the frame by its title ("Message: <subject>"), the label above it as text, a link by its text, the box of a remote image as "Remote image not loaded" and its `alt`; at 200% zoom the frame scrolls inside itself and the label stays in view; on the link page focus starts on the `h1`, then the address, the button "Open <host>" and "Back to the message". `web/tests/pages/inbox/message-html.test.tsx` runs axe and the focus order in jsdom; the frame's content is outside the app's DOM there.

## Rules

- Accessible names contain the visible text (`label-content-name-mismatch`); add context with visually hidden text (`.sr-only`), not with an `aria-label` that replaces it.
- Scrollable regions are focusable (`tabindex="0"` on overflowing `<pre>`).
- Body text and code comments use `--ink-2` or stronger on `--sunken`; `--ink-3` is for large or non-essential text only.
- Animations respect `prefers-reduced-motion` and the HTML holds their final state.

## TODO

- [x] Fix the web app a11y warnings Biome reports (`useSemanticElements`, `noAutofocus`, `useKeyWithClickEvents`, `noStaticElementInteractions`, `noNoninteractiveTabindex`, `useAriaPropsSupportedByRole`), then make those rules errors in `biome.json`. Done 2026-12-24: the segmented switch (`ViewSwitch`) is native radios, the criteria's groups are fieldsets, the inline receipt a named `section`, the redaction bar an SVG; the two suppressions are above.
- [x] axe tests for the web app screens (Playwright, both themes) served by a dev enclave in CI: `web/tests/e2e/specs/a11y.spec.ts`, in Chromium and WebKit, and the signed-out screens in Firefox.
- [ ] axe on the signed-in screens in Firefox: Playwright's Firefox (1.65) content process dies with SIGSEGV in about one run in three while axe analyzes a connection's page or the consent screen after the screens before them, here and in CI, before and after the a11y refactor (#290); neither page alone, analyzed 40 times, does it, and skipping the message's frame does not help. Find the trigger (a Firefox bug, or something of the app's that a real Firefox would hit too) and run them in Firefox.
- [ ] axe on the web app at a phone's width and on the admin panel (it needs the super admin's one address and passkey only, so a test of its own with Chromium's authenticator), and its focus ring seen in a real browser.
