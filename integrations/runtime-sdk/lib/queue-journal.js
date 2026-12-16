// Opt in only when the driver owns a waiting input.
// The driver supplies private, atomic storage and the meaning of a dispatch and an echo.
// Writes are synchronous so no edit can interleave with the final check before native I/O.
const MAX_BYTES = 64 * 1024 * 1024 // An edit returns the whole queue in a single RPC frame.
const MAX_RECEIPTS = 512

export function createQueueJournal({ owner, read, write, validMarker, validEcho }) {
  const sessions = new Map()
  const unavailable = new Set()

  function validInput(input) {
    return typeof input?.text === 'string' && Array.isArray(input.images) &&
      input.images.every(image => typeof image?.data === 'string' && typeof image.mime === 'string') &&
      (input.clientMsgId === undefined || typeof input.clientMsgId === 'string') &&
      (input.resumeKey === undefined || typeof input.resumeKey === 'string') &&
      (input.dispatch === undefined || validMarker(input.dispatch))
  }

  function restore(id) {
    if (sessions.has(id)) return sessions.get(id).inputs
    try {
      const data = read(id, MAX_BYTES)
      if (data === undefined) return []
      if (data.version !== 1 || data.owner !== owner || data.id !== id ||
          !Array.isArray(data.inputs) || !data.inputs.every(validInput) ||
          !Array.isArray(data.receipts) || data.receipts.length > MAX_RECEIPTS ||
          !data.receipts.every(r => typeof r?.clientMsgId === 'string' &&
            (r.echo === undefined || validEcho(r.echo)))) throw new Error('Invalid queue')
      unavailable.delete(id)
      sessions.set(id, { inputs: data.inputs, receipts: data.receipts })
      return data.inputs
    } catch (error) {
      if (error?.code !== 'ENOENT') unavailable.add(id)
      return []
    }
  }

  function save(id, inputs, receipts = sessions.get(id)?.receipts ?? []) {
    if (unavailable.has(id) || !inputs.every(validInput)) throw new Error('Invalid queue')
    const state = { inputs, receipts: receipts.slice(-MAX_RECEIPTS) }
    // Never serialize the whole RPC, environment or authorization.
    const safe = inputs.map(({ text, images, clientMsgId, resumeKey, dispatch }) => ({
      text, images: images.map(({ mime, data }) => ({ mime, data })), clientMsgId, resumeKey, dispatch,
    }))
    const json = JSON.stringify({ version: 1, owner, id, inputs: safe, receipts: state.receipts })
    const reserve = inputs.reduce((n, input) => n + (input.dispatch ? 0 : 128), 0)
    if (Buffer.byteLength(json) + reserve > MAX_BYTES) throw new Error('Queue too large')
    write(id, json)
    sessions.set(id, state)
  }

  function replace(id, before, after) {
    // Keep the payload for inputs that left the visible queue during setup or dispatch.
    const visible = new Set(before), kept = new Set(after)
    const held = restore(id).filter(input => !visible.has(input))
    const receipts = sessions.get(id)?.receipts.slice() ?? []
    for (const input of before) {
      if (input.clientMsgId && !kept.has(input)) receipts.push({ clientMsgId: input.clientMsgId })
    }
    save(id, [...held, ...after], receipts)
  }

  function dispatch(id, input, marker) {
    if (input.dispatch) return
    const state = sessions.get(id)
    if (!state?.inputs.includes(input)) throw new Error('The input was withdrawn')
    input.dispatch = marker
    try {
      save(id, state.inputs)
    } catch (error) {
      delete input.dispatch
      throw error
    }
  }

  function confirm(id, matches) {
    const state = sessions.get(id)
    if (!state || !matches.size) return
    const receipts = state.receipts.slice()
    const pending = state.inputs.filter(input => {
      const echo = matches.get(input)
      if (!input.dispatch || !echo || !validEcho(echo)) return true
      if (input.clientMsgId) receipts.push({ clientMsgId: input.clientMsgId, echo })
      return false
    })
    if (pending.length === state.inputs.length) return
    save(id, pending, receipts)
    return pending
  }

  function amend(id, updates) {
    const state = sessions.get(id)
    if (!state || !updates.size) return
    let changed = false
    const receipts = state.receipts.map(receipt => {
      const echo = updates.get(receipt.clientMsgId)
      if (!receipt.echo || !echo || receipt.echo.ordinal !== echo.ordinal || !validEcho(echo)) return receipt
      changed = true
      return { ...receipt, echo }
    })
    if (!changed) return
    save(id, state.inputs, receipts)
    return state.inputs
  }

  return {
    restore, replace, dispatch, confirm, amend,
    state: id => sessions.get(id),
    unavailable: id => unavailable.has(id),
    clear(id) {
      const inputs = restore(id)
      if (unavailable.has(id)) throw new Error('Invalid queue')
      if (inputs.length) replace(id, inputs, [])
    },
    lookup(id, clientMsgId) {
      if (!clientMsgId) return
      const state = sessions.get(id)
      const receipt = state?.receipts.find(r => r.clientMsgId === clientMsgId)
      if (receipt) return receipt.echo ? 'confirmed' : 'withdrawn'
      const input = state?.inputs.find(i => i.clientMsgId === clientMsgId)
      if (input) return input.dispatch ? 'uncertain' : 'waiting'
    },
  }
}
