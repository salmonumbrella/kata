import { expect, it } from 'vitest'
import { orvalFetch } from '../api/client'
import { parseExact } from './exactJSON'

it('round trips exact option numbers and ordinary JSON values', () => {
  const text = '{"options":[9007199254740993,1.10,"1.10",null,true]}'
  expect(JSON.stringify(parseExact(text))).toBe(text)
})

it('reports invalid JSON', () => {
  expect(() => parseExact('{')).toThrow(SyntaxError)
})

it('preserves exact numbers when decoding a Cron conflict', async () => {
  const text = '{"error":{"data":{"current":{"definition":{"options":[9007199254740993,1.10]}}}}}'
  const result = await orvalFetch<{ data: unknown }>(
    '/api/v1/projects/1/cron/jobs/example',
    { method: 'PUT', parseJSON: parseExact },
    async () =>
      new Response(text, { status: 409, headers: { 'Content-Type': 'application/json' } }),
  )
  expect(JSON.stringify(result.data)).toBe(text)
})
