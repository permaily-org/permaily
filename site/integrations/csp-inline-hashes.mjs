// Keeps the site's CSP strict without hand-kept hashes. After the build, for every page:
//
// - Inline style attributes are moved out of the HTML. The site's own components write none, but
//   Starlight (define:vars, its search dialog) and Expressive Code (token colours, wrapped lines) do,
//   and the CSP allows no inline style attribute. Each one becomes a data-s attribute and a rule in one
//   <style> per page, whose SHA-256 joins style-src.
// - Astro's CSP support hashes the inline scripts it renders itself, but some inline scripts rendered by
//   Starlight components are not registered. This adds the SHA-256 of every inline <script> that the
//   page's CSP <meta> does not cover yet.

import { createHash } from 'node:crypto';
import { readdir, readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const META = /(<meta http-equiv="content-security-policy" content=")([^"]*)(")/;
const INLINE_SCRIPT = /<script(?![^>]*\bsrc=)([^>]*)>([\s\S]*?)<\/script>/g;
// The contents of script and style elements are not markup, so they are left alone.
const RAW_TEXT = /(<script\b[^>]*>[\s\S]*?<\/script>|<style\b[^>]*>[\s\S]*?<\/style>)/gi;
// A start tag, with quoted attribute values that may hold '>'.
const START_TAG =
  /<[a-zA-Z][^\s/>]*(?:\s+[^\s"'>/=]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'=<>`]+))?)*\s*\/?>/g;
const STYLE_ATTR = /\sstyle\s*=\s*(?:"([^"]*)"|'([^']*)')/;
// Expressive Code colours a token through its style attribute's custom properties, and selects the token by it.
const EC_TOKEN = "span[style^='--']";
const EC_TOKEN_MOVED = "span:is([style^='--'],[data-s^='--'])";

const sha256 = (text) => `'sha256-${createHash('sha256').update(text).digest('base64')}'`;

const decode = (value) =>
  value
    .replace(/&quot;/g, '"')
    .replace(/&#0*39;|&#x0*27;|&apos;/gi, "'")
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&amp;/g, '&');

async function files(dir, extension) {
  const entries = await readdir(dir, { withFileTypes: true });
  const nested = await Promise.all(
    entries.map((e) => {
      const full = join(dir, e.name);
      if (e.isDirectory()) return files(full, extension);
      return e.name.endsWith(extension) ? [full] : [];
    }),
  );
  return nested.flat();
}

/**
 * Moves every inline style attribute of a page into one hashed <style>. An element keeps its
 * declarations as data-s, which names its rule: a custom property first stays first, so a selector
 * such as Expressive Code's can still tell a token by it.
 */
export function moveInlineStyles(html) {
  const meta = html.match(META);
  if (!meta) return html;
  const rules = new Map();
  const parts = html.split(RAW_TEXT);
  for (let i = 0; i < parts.length; i += 2) {
    parts[i] = parts[i].replace(START_TAG, (tag) => {
      const found = tag.match(STYLE_ATTR);
      if (!found) return tag;
      const declarations = decode(found[1] ?? found[2])
        .trim()
        .replace(/;+$/, '');
      if (/[<>&"\\{}]/.test(declarations)) {
        throw new Error(`csp-inline-hashes: cannot move the inline style "${declarations}"`);
      }
      if (!declarations) return tag.replace(STYLE_ATTR, '');
      const name = declarations.replace(/\s+/g, ' ');
      rules.set(name, `[data-s="${name}"]{${declarations}}`);
      return tag.replace(STYLE_ATTR, ` data-s="${name}"`);
    });
  }
  if (!rules.size) return html;
  const css = [...rules.values()].join('');
  const policy = meta[2].replace(
    /style-src ([^;]*)(;|$)/,
    (_, sources, end) => `style-src ${sources} ${sha256(css)}${end}`,
  );
  if (policy === meta[2]) throw new Error('csp-inline-hashes: the CSP has no style-src');
  return parts
    .join('')
    .replace('</head>', `<style>${css}</style></head>`)
    .replace(META, `$1${policy}$3`);
}

export function addInlineScriptHashes(html) {
  const meta = html.match(META);
  if (!meta) return html;
  let policy = meta[2];
  for (const [, attrs, body] of html.matchAll(INLINE_SCRIPT)) {
    // Data blocks (JSON-LD) are not executed, so CSP does not apply to them.
    if (/type="application\/(ld\+)?json"/.test(attrs) || !body.trim()) continue;
    const hash = sha256(body);
    if (policy.includes(hash)) continue;
    policy = policy.replace(
      /script-src ([^;]*);/,
      (_, sources) => `script-src ${sources} ${hash};`,
    );
  }
  return html.replace(META, `$1${policy}$3`);
}

export default function cspInlineHashes() {
  return {
    name: 'csp-inline-hashes',
    hooks: {
      'astro:build:done': async ({ dir, logger }) => {
        const root = fileURLToPath(dir);
        const pages = await files(root, '.html');
        let changed = 0;
        let tokens = false;
        for (const file of pages) {
          const before = await readFile(file, 'utf8');
          const after = addInlineScriptHashes(moveInlineStyles(before));
          tokens ||= after.includes(`data-s="--0:`);
          if (after !== before) {
            await writeFile(file, after);
            changed++;
          }
        }
        // Expressive Code's stylesheet selects a token by its style attribute; let it select the moved ones too.
        let patched = 0;
        for (const file of await files(root, '.css')) {
          const css = await readFile(file, 'utf8');
          if (!css.includes(EC_TOKEN)) continue;
          await writeFile(file, css.replaceAll(EC_TOKEN, EC_TOKEN_MOVED));
          patched++;
        }
        if (tokens && !patched) {
          throw new Error(
            `csp-inline-hashes: no stylesheet selects ${EC_TOKEN}; code would lose its colours`,
          );
        }
        logger.info(
          `moved inline styles and added missing script hashes in ${changed} of ${pages.length} pages`,
        );
      },
    },
  };
}
