// What the "set" command can change on a node, shown when the node has it.
function WakeSwitch({ node, onSet }) {
  const wake = node.settings?.wake
  if (wake === undefined || wake === null) return null
  return (
    <button
      type="button"
      className={`node-setting ${wake ? 'on' : 'off'}`}
      title={wake ? 'The wake word is on: switch it off' : 'The wake word is off: switch it on'}
      onClick={() => onSet(node.node_id, { wake: !wake })}
    >
      Wake word: {wake ? 'on' : 'off'}
    </button>
  )
}

function NodeGrid({ nodes, onSet }) {
  if (!nodes || nodes.length === 0) {
    return (
      <div className="card">
        <h2>Nodes</h2>
        <p>No nodes registered yet.</p>
      </div>
    )
  }

  return (
    <div className="card">
      <h2>Nodes</h2>
      <div className="node-grid">
        {nodes.map((node) => (
          <div key={node.node_id} className="card node-card">
            <h3>{node.node_id}</h3>
            <span className={`badge ${node.state?.toLowerCase() || 'idle'}`}>
              {node.state || 'IDLE'}
            </span>
            <span className="node-meta">
              Type: {node.type || 'unknown'}
              {node.answer === 'call' ? ' (has to be answered)' : ''}
            </span>
            <WakeSwitch node={node} onSet={onSet} />
          </div>
        ))}
      </div>
    </div>
  )
}

export default NodeGrid
