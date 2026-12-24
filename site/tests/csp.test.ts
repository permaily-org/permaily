// The build step that keeps inline style attributes out of the HTML (integrations/csp-inline-hashes.mjs).

import { createHash } from 'node:crypto';
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { describe, expect, it } from 'vitest';
import { moveInlineStyles } from '../integrations/csp-inline-hashes.mjs';

const page = (head: string, body: string) =>
  `<!DOCTYPE html><html><head><meta http-equiv="content-security-policy" content="default-src 'self'; style-src 'self' 'sha256-x';">${head}</head><body>${body}</body></html>`;
const hash = (css: string) => `'sha256-${createHash('sha256').update(css).digest('base64')}'`;

describe('moveInlineStyles', () => {
  it('moves each style attribute into one hashed <style>, once per distinct value', () => {
    const out = moveInlineStyles(
      page(
        '',
        `<span style="--0:#F1F1EC;--1:#131312">a</span><span style="--0:#F1F1EC;--1:#131312">b</span><dialog aria-label="a > b" style="padding: 0;"></dialog>`,
      ),
    );
    const css =
      '[data-s="--0:#F1F1EC;--1:#131312"]{--0:#F1F1EC;--1:#131312}[data-s="padding: 0"]{padding: 0}';
    expect(out).not.toMatch(/\sstyle=/);
    expect(out).toContain('<span data-s="--0:#F1F1EC;--1:#131312">a</span>');
    expect(out).toContain('<dialog aria-label="a > b" data-s="padding: 0"></dialog>');
    expect(out).toContain(`<style>${css}</style></head>`);
    expect(out).toContain(`style-src 'self' 'sha256-x' ${hash(css)};`);
  });

  it('leaves the contents of scripts and styles alone', () => {
    const script = `<script>el.innerHTML = '<b style="color:red">';</script>`;
    const out = moveInlineStyles(page(script, '<p>no styles</p>'));
    expect(out).toContain(script);
    expect(out).not.toContain('data-s');
  });

  it('refuses a value it cannot move safely', () => {
    expect(() => moveInlineStyles(page('', `<i style="content:&quot;}&quot;"></i>`))).toThrow();
  });
});

// The step is for what Starlight and Expressive Code write. The site's own markup and scripts hold their state in classes.
describe("the site's own sources", () => {
  const src = join(import.meta.dirname, '..', 'src');
  const walk = (dir: string): string[] =>
    readdirSync(dir).flatMap((entry) => {
      const full = join(dir, entry);
      return statSync(full).isDirectory() ? walk(full) : [full];
    });
  for (const file of walk(src).filter((f) => /\.(astro|mdx?|ts|tsx|js|mjs|html)$/.test(f))) {
    it(`${relative(src, file)} writes no inline style attribute`, () => {
      const text = readFileSync(file, 'utf8');
      expect(
        text.match(/\sstyle\s*=\s*["'{`]|define:vars|setAttribute\(\s*['"`]style|\.cssText\b/g) ??
          [],
      ).toEqual([]);
    });
  }
});
