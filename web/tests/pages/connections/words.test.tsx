import { render } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import type * as api from '../../../src/lib/api.ts'
import { Sentence } from '../../../src/pages/connections/words.tsx'

// A sentence is the server's words (internal/query/sentence.go): a condition a model decides already ends in
// " (a model decides)", and every one of its parts is marked `model`. The app says it once, as the server wrote it.

/** The parts the server writes for "The message is about banking" (internal/query/sentence_test.go). */
const about: api.SentencePart[] = [
  { text: 'Mail ' },
  { text: 'about ', model: true },
  { text: '“banking”', value: true, model: true },
  { text: ' (a model decides)', model: true },
  { text: '.' },
]

function count(text: string, words: string): number {
  return text.split(words).length - 1
}

describe('Sentence', () => {
  it('says once that a model decides a condition, as the server wrote it', () => {
    const { container } = render(
      <Sentence sentence={{ lang: 'en', text: '', lead: [], lines: [{ parts: about }] }} />,
    )
    expect(container.textContent).toBe('Mail about “banking” (a model decides).')
    expect(count(container.textContent ?? '', 'a model decides')).toBe(1)
  })

  it('says it once in each group of a sentence of several', () => {
    const { container } = render(
      <Sentence
        sentence={{
          lang: 'en',
          text: '',
          lead: [{ text: 'Mail that meets all of these:' }],
          lines: [
            {
              parts: [
                { text: 'sent from an address at ' },
                { text: 'bank.example', value: true },
                { text: ', or ' },
                { text: 'about ', model: true },
                { text: '“travel”', value: true, model: true },
                { text: ' (a model decides)', model: true },
              ],
            },
            { parts: [{ text: 'with attachments' }, { text: '.' }] },
          ],
        }}
      />,
    )
    const items = container.querySelectorAll('li')
    expect(items[0]?.textContent).toBe(
      'sent from an address at bank.example, or about “travel” (a model decides)',
    )
    expect(count(container.textContent ?? '', 'a model decides')).toBe(1)
  })
})
