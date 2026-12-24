# 0043 No inline style attributes on the public site

Status: Accepted, built, not released.
Date: 2026-12-24

## Context

The site's CSP allowed inline style attributes (`style-src-attr 'unsafe-inline'`) because the demos wrote their final state as custom properties in `style`. That was a TODO in [threat-model.md](../threat-model.md). Removing the exception showed more style attributes than the demos': Starlight writes them through Astro's `define:vars` (the table of contents' `--depth`, the icons' `--sl-icon-size`) and in its search (`padding: 0`, `display: none`), and Expressive Code writes them for every coloured token (`--0`, `--1`), wrapped line (`--ecIndent`) and block (`--ecMaxLine`). Expressive Code's stylesheet selects a token by its style attribute (`span[style^='--']`). Neither has an option to write classes instead.

## Decision

- The site's own markup and scripts write no style attribute. A demo's final state is a class or an attribute selector; its script animates through `el.style.setProperty`, which CSP does not restrict. `site/tests/csp.test.ts` scans `site/src` for `style=`, `define:vars`, `setAttribute('style', …)` and `cssText`.
- After the build, `site/integrations/csp-inline-hashes.mjs` moves each style attribute the dependencies wrote into a `data-s` attribute that holds the declarations, and a rule `[data-s="…"]{…}` in one `<style>` per page whose SHA-256 joins `style-src`. It patches Expressive Code's stylesheet to select `[data-s^='--']` beside `[style^='--']`, and fails the build if a page has moved tokens and no stylesheet had that selector.
- `site/tests/content.test.ts` fails if a built page has a style attribute or its CSP says `'unsafe-inline'` or `style-src-attr`.

## Options not taken

- **Keep the exception.** An injected style attribute could restyle the page (hide or fake content); the rest of the policy is strict.
- **Override Starlight's components and write an Expressive Code plugin** to emit classes. More code tied to their internals than one build step, and Expressive Code's token colours are resolved per build (contrast adjustments), so the classes would still be generated.
- **Rules with `!important`** to match an inline style's priority. Nothing else sets those properties on those elements, and before and after screenshots of every page in both themes, desktop and mobile, were identical, so plain rules suffice and scripts can still override them.

## Consequences

A new dependency that writes style attributes keeps working, moved by the build. A dependency that adds style attributes at runtime through markup would be blocked by the CSP; `site/e2e/a11y.spec.ts` reports CSP violations on every page. If Expressive Code changes its token selector, the build fails instead of shipping uncoloured code.
