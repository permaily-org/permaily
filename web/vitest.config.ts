import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'

// Dates are written by Intl in the person's own time zone: the tests have one, so a day reads the same on
// every machine.
process.env.TZ = 'UTC'

// The tests have their own configuration and live in tests/, outside src/: nothing of them is part of
// `tsc -b` or `vite build`, so the built app is the same with or without them (docs/web.md).
export default defineConfig({
  plugins: [react()],
  test: {
    environment: 'jsdom',
    include: ['tests/**/*.test.{ts,tsx}'],
    setupFiles: ['tests/setup.ts'],
    // A test that waits on screens and the fake server takes a second or two; on a busy machine more than
    // the default five, and one cut short keeps running into the next test of its file.
    testTimeout: 30_000,
    coverage: {
      provider: 'v8',
      reporter: ['text'],
      // What talks to the server: every screen of the app, now that none runs on sample data (docs/web.md).
      include: [
        'src/lib/**',
        'src/components/SessionGate.tsx',
        'src/components/Confirm.tsx',
        'src/components/brands/**',
        'src/pages/auth/**',
        'src/pages/settings/signin/**',
        'src/pages/settings/account/**',
        'src/pages/admin/**',
        'src/pages/accounts/**',
        // Mailboxes read from a provider (ADR 0042).
        'src/pages/mailboxes/**',
        'src/pages/inbox/**',
        // The consent screen and the connections pages on the server (ADR 0030).
        'src/pages/consent/ConsentPage.tsx',
        'src/pages/consent/ChoiceDialog.tsx',
        'src/pages/consent/ConsentTerms.tsx',
        'src/pages/consent/PreviewPane.tsx',
        'src/pages/consent/preview.ts',
        'src/pages/connections/ConnectionsLayout.tsx',
        'src/pages/connections/ConnectionsPage.tsx',
        'src/pages/connections/ConnectionDetailPage.tsx',
        'src/pages/connections/words.tsx',
        // The rules screens on the server (ADR 0040).
        'src/pages/rules/RulesPage.tsx',
        'src/pages/rules/RuleEditorPage.tsx',
        'src/pages/rules/RulePreview.tsx',
        'src/pages/rules/CriteriaEditor.tsx',
        'src/pages/rules/criteria.ts',
        'src/pages/rules/shared.tsx',
        'src/pages/rules/words.ts',
        // The Activity screen on the account's record (ADR 0041).
        'src/pages/activity/**',
        // The overview, on the mailboxes, rules and connections the server answers.
        'src/pages/overview/**',
      ],
      // The measured values, rounded down. They only go up (docs/testing.md).
      thresholds: {
        'src/lib/**': { statements: 98, branches: 97, functions: 100, lines: 100 },
        'src/components/SessionGate.tsx': {
          statements: 98,
          branches: 97,
          functions: 100,
          lines: 100,
        },
        'src/components/Confirm.tsx': { statements: 96, branches: 91, functions: 94, lines: 100 },
        'src/components/brands/**': { statements: 100, branches: 100, functions: 100, lines: 100 },
        'src/pages/auth/**': { statements: 97, branches: 95, functions: 98, lines: 100 },
        'src/pages/settings/signin/**': { statements: 95, branches: 91, functions: 98, lines: 99 },
        'src/pages/settings/account/**': {
          statements: 96,
          branches: 90,
          functions: 100,
          lines: 99,
        },
        'src/pages/admin/**': { statements: 97, branches: 92, functions: 100, lines: 100 },
        'src/pages/accounts/**': { statements: 97, branches: 88, functions: 100, lines: 100 },
        'src/pages/mailboxes/**': { statements: 98, branches: 95, functions: 98, lines: 100 },
        'src/pages/inbox/**': { statements: 98, branches: 92, functions: 100, lines: 100 },
        'src/pages/consent/**': { statements: 95, branches: 89, functions: 98, lines: 98 },
        'src/pages/connections/**': { statements: 97, branches: 87, functions: 96, lines: 98 },
        'src/pages/rules/**': { statements: 90, branches: 79, functions: 93, lines: 94 },
        'src/pages/activity/**': { statements: 98, branches: 91, functions: 100, lines: 99 },
        'src/pages/overview/**': { statements: 100, branches: 97, functions: 100, lines: 100 },
      },
    },
  },
})
