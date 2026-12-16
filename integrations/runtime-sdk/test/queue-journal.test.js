import assert from 'node:assert/strict'
import { test } from 'node:test'
import { createQueueJournal } from '../lib/queue-journal.js'

function fixture() {
  let snapshot, fail = false
  const open = (owner = 'a') => createQueueJournal({
    owner, read: () => snapshot && JSON.parse(snapshot),
    write(id, json) { if (fail) throw new Error('disk full'); snapshot = json },
    validMarker: marker => Number.isSafeInteger(marker?.cursor),
    validEcho: echo => Number.isSafeInteger(echo?.index),
  })
  return { open, failing: next => { fail = next }, snapshot: () => snapshot }
}

test('a dequeue is not a receipt and an edit cannot discard an in-flight prompt', () => {
  const { open, snapshot } = fixture()
  const queue = open()
  const a = { text: 'Same', images: [], clientMsgId: 'one', env: { secret: 'not-stored' } }
  const b = { text: 'Same', images: [], clientMsgId: 'two' }
  const c = { text: '', images: [{ mime: 'image/png', data: 'aW1hZ2U=' }], clientMsgId: 'three' }
  queue.replace('s', [], [a, b, c])
  queue.replace('s', [b, c], [c])
  assert.doesNotMatch(snapshot(), /not-stored/)
  queue.dispatch('s', a, { cursor: 1 })
  const restored = open()
  const inputs = restored.restore('s')
  assert.deepEqual(inputs.map(input => input.clientMsgId), ['one', 'three'])
  assert.equal(restored.lookup('s', 'one'), 'uncertain')
  assert.equal(restored.lookup('s', 'two'), 'withdrawn')
  assert.equal(restored.lookup('s', 'three'), 'waiting')
  restored.confirm('s', new Map(inputs.map((input, i) => [input, { index: i }])))
  assert.equal(restored.lookup('s', 'one'), 'confirmed')
  assert.equal(restored.lookup('s', 'three'), 'waiting')
  assert.deepEqual(open().restore('s'), [c])
})

test('failed dispatch and foreign snapshots leave both memory and disk unchanged', () => {
  const { open, snapshot, failing } = fixture()
  const queue = open(), a = { text: 'Keep', images: [] }
  queue.replace('s', [], [a])
  const prior = snapshot()
  failing(true)
  assert.throws(() => queue.dispatch('s', a, { cursor: 4 }))
  assert.equal(a.dispatch, undefined)
  assert.throws(() => queue.clear('s'))
  assert.deepEqual(queue.state('s').inputs, [a])
  failing(false)
  const other = open('different')
  assert.deepEqual(other.restore('s'), [])
  assert.equal(other.unavailable('s'), true)
  assert.throws(() => other.replace('s', [], []))
  assert.equal(snapshot(), prior)
})

test('the first edit after a restart cannot overwrite an unread queue or another owner', () => {
  const { open, snapshot } = fixture()
  const first = { text: 'First', images: [], clientMsgId: 'one' }
  const next = { text: 'Next', images: [], clientMsgId: 'two' }
  open().replace('s', [], [first])
  const prior = snapshot()
  assert.throws(() => open('other').replace('s', [], [next]))
  assert.equal(snapshot(), prior)
  open().replace('s', [], [next])
  assert.deepEqual(open().restore('s'), [first, next])
  assert.throws(() => open('other').clear('s'))
  open().clear('s')
  const cleared = open()
  assert.deepEqual(cleared.restore('s'), [])
  assert.equal(cleared.lookup('s', 'one'), 'withdrawn')
  assert.equal(cleared.lookup('s', 'two'), 'withdrawn')
})

test('a failed confirmation keeps the dispatch uncertain across a restart', () => {
  const { open, failing } = fixture()
  const queue = open(), input = { text: 'Check', images: [], clientMsgId: 'one' }
  queue.replace('s', [], [input])
  queue.dispatch('s', input, { cursor: 1 })
  failing(true)
  assert.throws(() => queue.confirm('s', new Map([[input, { index: 2 }]])))
  assert.equal(queue.lookup('s', 'one'), 'uncertain')
  const cold = open()
  const [recovered] = cold.restore('s')
  assert.equal(cold.lookup('s', 'one'), 'uncertain')
  failing(false)
  cold.confirm('s', new Map([[recovered, { index: 2 }]]))
  const final = open()
  assert.deepEqual(final.restore('s'), [])
  assert.equal(final.lookup('s', 'one'), 'confirmed')
})

test('amend updates only confirmed receipts with matching ordinal and valid echo', () => {
  const { open } = fixture()
  const queue = open()
  const confirmed = { text: 'First', images: [], clientMsgId: 'one' }
  const withdrawn = { text: 'Drop', images: [], clientMsgId: 'two' }
  queue.replace('s', [], [confirmed, withdrawn])
  queue.replace('s', [withdrawn], [])
  queue.dispatch('s', confirmed, { cursor: 1 })
  queue.confirm('s', new Map([[confirmed, { index: 1, ordinal: 1, tag: 'a' }]]))
  assert.equal(queue.amend('s', new Map([['two', { index: 2, ordinal: 1 }]])), undefined)
  assert.equal(queue.amend('s', new Map([['one', { index: 1, ordinal: 9 }]])), undefined)
  assert.equal(queue.amend('s', new Map([['one', { index: 'bad', ordinal: 1 }]])), undefined)
  assert.deepEqual(queue.amend('s', new Map([['one', { index: 1, ordinal: 1, tag: 'b' }]])), [])
  const reloaded = open()
  reloaded.restore('s')
  assert.equal(reloaded.state('s').receipts.find(r => r.clientMsgId === 'one').echo.tag, 'b')
  assert.equal(reloaded.lookup('s', 'two'), 'withdrawn')
})
