// activity tells what a node is doing, from its state (a "node_state" event, or
// a node of /api/status): the words, and the kind, which is its colour.
export function activity({ call, conversation, sounding }) {
  if (call === 'ringing') return { kind: 'ringing', label: 'ringing' }
  if (call) return { kind: 'intercom', label: 'in a call' }
  switch (conversation?.state) {
    case 'listening':
      return { kind: 'listening', label: 'listening' }
    case 'thinking':
    case 'awaiting':
      return { kind: 'processing', label: 'thinking' }
  }
  if (sounding?.length) return { kind: 'speaking', label: sounding.join(' + ') }
  return { kind: 'idle', label: 'idle' }
}
