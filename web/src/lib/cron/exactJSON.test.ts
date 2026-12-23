import { expect, it } from 'vitest'
import { parseExact } from './exactJSON'

it('round trips exact option numbers and ordinary JSON values', () => {
  const text = '{"options":[9007199254740993,1.10,"1.10",null,true]}'
  expect(JSON.stringify(parseExact(text))).toBe(text)
})

it('reports invalid JSON', () => {
  expect(() => parseExact('{')).toThrow(SyntaxError)
})
