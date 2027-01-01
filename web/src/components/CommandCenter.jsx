import { useEffect, useRef, useState } from 'react'

// Tab definitions. `id` maps to a different backend call:
//  - say        -> POST /api/execute {action:'tts'}  (plays TTS on a node)
//  - tts        -> POST /api/synthesize               (renders TTS to a WAV file only)
//  - ask        -> POST /api/ask                      (prompt -> listen -> ASR, returns text)
//  - asr        -> POST /api/execute {action:'asr'}
//  - speaker_id -> POST /api/execute {action:'speaker_id'}
//  - plugin     -> POST /api/execute {action:'plugin'} (a command for a plugin from GET /api/plugins)
const TABS = [
  { id: 'say', label: 'Say', hint: 'Speak text on a node' },
  { id: 'tts', label: 'TTS', hint: 'Render text to a WAV file (no playback)' },
  { id: 'ask', label: 'Ask', hint: 'Speak a prompt, listen, and transcribe the reply' },
  { id: 'intercom', label: 'Intercom', hint: 'Put nodes in a live call together' },
  { id: 'plugin', label: 'Plugin', hint: 'Send a command to a plugin' },
  { id: 'asr', label: 'ASR', hint: 'Transcribe an audio file' },
  { id: 'speaker_id', label: 'Speaker ID', hint: 'Identify the speaker in an audio file' },
]

function CommandCenter({ nodes, onExecute, onSynthesize, onAsk, onReloadSpeakers, onLoadPlugins, onEvent }) {
  const [activeTab, setActiveTab] = useState('say')
  const [nodeId, setNodeId] = useState('all')
  const [intercomNodes, setIntercomNodes] = useState([])
  const [intercomDuration, setIntercomDuration] = useState(60)
  const [callMode, setCallMode] = useState('node')
  const [plugins, setPlugins] = useState([])
  const [pluginId, setPluginId] = useState('')
  const [pluginCommand, setPluginCommand] = useState('hangup')
  const [pluginNode, setPluginNode] = useState('')
  const [pluginArgs, setPluginArgs] = useState('')
  const [text, setText] = useState('')
  const [filename, setFilename] = useState('')
  const [audioFile, setAudioFile] = useState('')
  const [priority, setPriority] = useState(10)
  const [requireSpeakerId, setRequireSpeakerId] = useState(false)
  const [vadTimeout, setVadTimeout] = useState(10)
  const [loading, setLoading] = useState(false)
  const [lastResult, setLastResult] = useState(null)
  // The Say whose outcome has not come yet. The server only acknowledges a
  // Say; whether it was spoken, or why not, comes as an event of its request.
  const awaitedSay = useRef(null)

  useEffect(() => onEvent((event) => {
    const say = awaitedSay.current
    if (!say || event.request_id !== say.requestId) return
    if (event.event !== 'tts_completed' && event.event !== 'error') return
    awaitedSay.current = null
    setLastResult(event)
  }), [onEvent])

  const nodeOptions = [
    { value: 'all', label: 'All Nodes' },
    ...(nodes || []).map((n) => ({ value: n.node_id, label: n.node_id })),
  ]
  const singleNodeOptions = (nodes || []).map((n) => ({ value: n.node_id, label: n.node_id }))

  const activeMeta = TABS.find((t) => t.id === activeTab)

  // selectTab switches tabs, seeding the intercom participant set with the first
  // two available nodes (connecting takes at least two).
  const selectTab = (id) => {
    if (id === 'intercom' && intercomNodes.length < 2) {
      setIntercomNodes(singleNodeOptions.slice(0, 2).map((o) => o.value))
    }
    if (id === 'plugin') {
      refreshPlugins()
    }
    setActiveTab(id)
    awaitedSay.current = null
    setLastResult(null)
  }

  // refreshPlugins reads the configured plugins and what each is doing.
  const refreshPlugins = async () => {
    try {
      const list = await onLoadPlugins()
      setPlugins(list)
      setPluginId((current) => (list.some((p) => p.id === current) ? current : list[0]?.id ?? ''))
    } catch (err) {
      setLastResult({ status: 'error', error_message: err.message })
    }
  }

  // toggleIntercomNode adds or removes a node from the participant set.
  const toggleIntercomNode = (value) => {
    setIntercomNodes((prev) =>
      prev.includes(value) ? prev.filter((v) => v !== value) : [...prev, value]
    )
  }

  const handleSubmit = async (e) => {
    e.preventDefault()
    setLoading(true)
    setLastResult(null)
    awaitedSay.current = null

    try {
      let result
      if (activeTab === 'say') {
        const say = { requestId: `dashboard-${Date.now()}-${Math.random().toString(36).slice(2)}` }
        awaitedSay.current = say
        const accepted = await onExecute('tts', { request_id: say.requestId, node_id: nodeId, text, priority: Number(priority), call_mode: callMode || undefined })
        // The outcome may have come before the acknowledgement: it stays.
        if (awaitedSay.current !== say) return
        result = accepted
      } else if (activeTab === 'tts') {
        result = await onSynthesize({ text, filename, priority: Number(priority) })
      } else if (activeTab === 'ask') {
        result = await onAsk({
          node_id: nodeId === 'all' ? '' : nodeId,
          text,
          require_speaker_id: requireSpeakerId,
          vad_timeout_seconds: Number(vadTimeout),
          priority: Number(priority),
          call_mode: callMode ? 'node' : undefined,
        })
      } else if (activeTab === 'intercom') {
        if (intercomNodes.length < 2) {
          throw new Error('Select at least two nodes to connect')
        }
        result = await onExecute('intercom', {
          node_ids: intercomNodes,
          duration_seconds: Number(intercomDuration),
        })
      } else if (activeTab === 'plugin') {
        if (!pluginId) {
          throw new Error('No plugin is configured on the server')
        }
        let args
        if (pluginArgs.trim() !== '') {
          try {
            args = JSON.parse(pluginArgs)
          } catch (err) {
            throw new Error(`Args are not valid JSON: ${err.message}`)
          }
        }
        result = await onExecute('plugin', {
          plugin: pluginId,
          command: pluginCommand.trim(),
          node_id: pluginNode || undefined,
          args,
        })
        refreshPlugins()
      } else {
        // asr / speaker_id
        result = await onExecute(activeTab, {
          node_id: nodeId === 'all' ? '' : nodeId,
          audio_file: audioFile,
          priority: Number(priority),
        })
      }
      setLastResult(result)
    } catch (err) {
      awaitedSay.current = null
      setLastResult({ status: 'error', error_message: err.message })
    } finally {
      setLoading(false)
    }
  }

  const handleReload = async () => {
    setLoading(true)
    try {
      const result = await onReloadSpeakers()
      setLastResult(result)
    } catch (err) {
      setLastResult({ status: 'error', error_message: err.message })
    } finally {
      setLoading(false)
    }
  }

  // handleIntercomExit takes the first selected node out of its call
  // ('intercom_leave': the call goes on for the others) or ends that call for
  // everyone ('intercom_stop').
  const handleIntercomExit = async (action) => {
    const a = intercomNodes[0]
    if (!a) {
      setLastResult({ status: 'error', error_message: 'Select a node that is in the call' })
      return
    }
    setLoading(true)
    setLastResult(null)
    try {
      const result = await onExecute(action, { node_id: a })
      setLastResult(result)
    } catch (err) {
      setLastResult({ status: 'error', error_message: err.message })
    } finally {
      setLoading(false)
    }
  }

  return (
    <div className="card command-center">
      <h2>Command Center</h2>

      <div className="command-tabs">
        {TABS.map((tab) => (
          <button
            key={tab.id}
            className={activeTab === tab.id ? 'active' : ''}
            onClick={() => selectTab(tab.id)}
          >
            {tab.label}
          </button>
        ))}
      </div>

      {activeMeta?.hint && <p className="hint">{activeMeta.hint}</p>}

      <form className="command-form" onSubmit={handleSubmit}>
        {activeTab === 'say' && (
          <>
            <label>
              Target Node
              <select value={nodeId} onChange={(e) => setNodeId(e.target.value)}>
                {nodeOptions.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Text to speak
              <textarea
                rows={3}
                value={text}
                onChange={(e) => setText(e.target.value)}
                placeholder="Enter text to speak on the node..."
                required
              />
            </label>
          </>
        )}

        {activeTab === 'tts' && (
          <>
            <label>
              Text to synthesize
              <textarea
                rows={3}
                value={text}
                onChange={(e) => setText(e.target.value)}
                placeholder="Enter text to render to a WAV file..."
                required
              />
            </label>
            <label>
              Output filename <span className="hint">(optional, saved under models/tts_cache)</span>
              <input
                type="text"
                value={filename}
                onChange={(e) => setFilename(e.target.value)}
                placeholder="auto-generated if empty (e.g. greeting.wav)"
              />
            </label>
          </>
        )}

        {activeTab === 'ask' && (
          <>
            <label>
              Target Node
              <select value={nodeId} onChange={(e) => setNodeId(e.target.value)}>
                {singleNodeOptions.length === 0 && <option value="">No nodes available</option>}
                {singleNodeOptions.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Prompt to speak <span className="hint">(optional)</span>
              <textarea
                rows={2}
                value={text}
                onChange={(e) => setText(e.target.value)}
                placeholder="Spoken before listening, e.g. 'How can I help you?'"
              />
            </label>
            <div className="form-row">
              <label>
                VAD timeout (s)
                <input
                  type="number"
                  value={vadTimeout}
                  onChange={(e) => setVadTimeout(e.target.value)}
                  min={1}
                  max={120}
                />
              </label>
              <label className="checkbox-label">
                <input
                  type="checkbox"
                  checked={requireSpeakerId}
                  onChange={(e) => setRequireSpeakerId(e.target.checked)}
                />
                Require Speaker ID
              </label>
            </div>
          </>
        )}

        {activeTab === 'intercom' && (
          <>
            <label>
              Participants <span className="hint">(select two or more nodes to connect)</span>
              <div className="intercom-participants">
                {singleNodeOptions.length === 0 && <span className="hint">No nodes available</span>}
                {singleNodeOptions.map((opt) => (
                  <label key={opt.value} className="checkbox-label">
                    <input
                      type="checkbox"
                      checked={intercomNodes.includes(opt.value)}
                      onChange={() => toggleIntercomNode(opt.value)}
                    />
                    {opt.label}
                  </label>
                ))}
              </div>
            </label>
            <label>
              Lasts at least (seconds) <span className="hint">(from now; 0 = server default)</span>
              <input
                type="number"
                value={intercomDuration}
                onChange={(e) => setIntercomDuration(e.target.value)}
                min={0}
                max={3600}
              />
            </label>
            <p className="hint">
              Connecting starts a call, or brings the selected nodes into the call one of them is
              already in. While a node is in a call, the call is its only audio: whatever it was
              saying is cut off, and a Say or Ask for it happens inside the call (or fails, as
              chosen on those tabs). Each
              participant hears all the others, and a chime marks every join and leave. Leave takes
              the first selected node out of its call; Stop ends that call for everyone. To join a
              call from a browser or a phone, use the intercom page (/intercom).
            </p>
          </>
        )}

        {activeTab === 'plugin' && (
          <>
            <label>
              Plugin
              <select value={pluginId} onChange={(e) => setPluginId(e.target.value)}>
                {plugins.length === 0 && <option value="">No plugins configured</option>}
                {plugins.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.id} ({p.type})
                  </option>
                ))}
              </select>
            </label>
            {plugins
              .filter((p) => p.id === pluginId)
              .map((p) => (
                <p key={p.id} className="hint">
                  {p.ready ? 'Ready' : 'Not ready'}: {p.detail}
                </p>
              ))}
            <div className="form-row">
              <label>
                Command
                <input
                  type="text"
                  value={pluginCommand}
                  onChange={(e) => setPluginCommand(e.target.value)}
                  placeholder="hangup"
                  list="plugin-commands"
                  required
                />
                <datalist id="plugin-commands">
                  <option value="hangup" />
                </datalist>
              </label>
              <label>
                Node
                <select value={pluginNode} onChange={(e) => setPluginNode(e.target.value)}>
                  <option value="">(none)</option>
                  {singleNodeOptions.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </label>
            </div>
            <label>
              Args <span className="hint">(JSON object, optional)</span>
              <input
                type="text"
                value={pluginArgs}
                onChange={(e) => setPluginArgs(e.target.value)}
                placeholder='{}'
              />
            </label>
            <p className="hint">
              A plugin reports with events: watch the event feed. The node a plugin adds is used
              from the other tabs: for telegram_call, TTS, Ask and Intercom on its node ring the
              group and happen when somebody comes in; &quot;hangup&quot; here takes gocalis out of the
              voice chat.
            </p>
          </>
        )}

        {(activeTab === 'asr' || activeTab === 'speaker_id') && (
          <>
            <label>
              Target Node
              <select value={nodeId} onChange={(e) => setNodeId(e.target.value)}>
                {nodeOptions.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
              <span className="hint">Optional metadata for ASR/SpeakerID results.</span>
            </label>
            <label>
              Audio File Path
              <input
                type="text"
                value={audioFile}
                onChange={(e) => setAudioFile(e.target.value)}
                placeholder="/path/to/audio.wav"
                required
              />
            </label>
          </>
        )}

        {(activeTab === 'say' || activeTab === 'ask') && (
          <label>
            If the node is in an intercom call <span className="hint">(the call owns its speaker)</span>
            <select
              value={activeTab === 'ask' && callMode === 'all' ? 'node' : callMode}
              onChange={(e) => setCallMode(e.target.value)}
            >
              <option value="node">Inside the call, for the node alone</option>
              {activeTab === 'say' && <option value="all">Inside the call, for everyone</option>}
              <option value="">Fail</option>
            </select>
          </label>
        )}

        {activeTab !== 'intercom' && activeTab !== 'plugin' && (
          <div className="form-row">
            <label>
              Priority
              <input
                type="number"
                value={priority}
                onChange={(e) => setPriority(e.target.value)}
                min={0}
                max={100}
              />
            </label>
          </div>
        )}

        <div className="command-actions">
          <button type="submit" className="btn" disabled={loading}>
            {loading ? 'Sending...' : activeTab === 'intercom' ? 'Connect' : activeTab === 'plugin' ? 'Send' : `Run ${activeMeta?.label ?? activeTab}`}
          </button>
          {activeTab === 'intercom' ? (
            <>
              <button type="button" className="btn btn-secondary" onClick={() => handleIntercomExit('intercom_leave')} disabled={loading}>
                Leave
              </button>
              <button type="button" className="btn btn-secondary" onClick={() => handleIntercomExit('intercom_stop')} disabled={loading}>
                Stop
              </button>
            </>
          ) : (
            <button type="button" className="btn btn-secondary" onClick={handleReload} disabled={loading}>
              Reload Speakers
            </button>
          )}
        </div>
      </form>

      {lastResult && <ResultView tab={activeTab} result={lastResult} />}
    </div>
  )
}

// ResultView renders each tab's differently-shaped response.
function ResultView({ tab, result }) {
  const isError = result.status === 'error' || result.event === 'error'
  const rows = []
  let audioSrc = null
  let downloadName = null

  if (isError) {
    rows.push(['Error', result.error_message || result.message || 'unknown error'])
  } else if (tab === 'tts') {
    rows.push(['Status', result.status])
    if (result.file) rows.push(['File', result.file])
    if (result.duration_seconds != null) rows.push(['Duration', `${result.duration_seconds.toFixed(2)}s`])
    if (result.sample_rate) rows.push(['Sample rate', `${result.sample_rate} Hz`])
    if (result.audio_wav_base64) {
      audioSrc = `data:audio/wav;base64,${result.audio_wav_base64}`
      downloadName = result.filename || 'tts.wav'
    }
  } else if (tab === 'ask') {
    rows.push(['Status', result.status])
    rows.push(['Heard', result.transcription || '(nothing)'])
    if (result.speaker) rows.push(['Speaker', result.speaker])
    if (result.error_message) rows.push(['Message', result.error_message])
  } else {
    // say: the acknowledgement, then the node's outcome. asr / speaker_id: the
    // acknowledgement only (the result appears in the Event Log).
    const waiting = tab === 'say' && result.status === 'accepted'
    rows.push(['Status', waiting ? 'accepted, waiting for the node…' : result.status || result.event])
    if (result.message) rows.push(['Message', result.message])
  }

  return (
    <div className="card result-view" style={{ background: 'var(--accent-bg)', marginTop: 8 }}>
      <strong>Result</strong>
      <dl className="result-list">
        {rows.map(([k, v]) => (
          <div key={k} className="result-row">
            <dt>{k}</dt>
            <dd className={isError && k === 'Error' ? 'result-error' : ''}>{String(v)}</dd>
          </div>
        ))}
      </dl>
      {audioSrc && (
        <div className="result-audio">
          <audio controls src={audioSrc} />
          <a className="btn btn-secondary" href={audioSrc} download={downloadName}>
            Download {downloadName}
          </a>
        </div>
      )}
    </div>
  )
}

export default CommandCenter
