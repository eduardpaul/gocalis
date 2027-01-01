module.exports = function(RED) {
    function GocalisPlayNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);
        this.nodeId = config.nodeId || "default";
        this.nodeIdType = config.nodeIdType || "str";
        this.priority = parseInt(config.priority) || 0;
        // What to do when the node is in an intercom call: "" fails, "node"
        // runs inside the call for the node alone, "all" for the whole call.
        this.callMode = config.callMode || "";
        this.role = config.role || "announcement";
        this.loop = !!config.loop;

        const node = this;

        node.on('input', async function(msg, send, done) {
            send = send || function() { node.send.apply(node, arguments); };
            done = done || function(err) { if (err) { node.error(err, msg); } };

            if (!node.server) {
                node.status({ fill: "red", shape: "ring", text: "missing config" });
                done("Missing Gocalis configuration");
                return;
            }

            // What to play: msg.items (recordings and texts, one after the
            // other), or one recording, a base64 WAV (PCM16) or Ogg Opus file:
            // the top-level audio fields (as gocalis-ask and the wake trigger
            // give them), or one nested in msg.payload.
            let items = msg.items;
            if (items === undefined) {
                const nested = msg.payload && typeof msg.payload === 'object' ? msg.payload : {};
                const recording = msg.audio_base64 || msg.audio_wav_base64 || nested.audio_wav_base64 || nested.recording || msg.recording;
                items = typeof recording === 'string' ? [{ audio_base64: recording }] : [];
            }
            if (!Array.isArray(items) || items.length === 0) {
                node.status({ fill: "yellow", shape: "ring", text: "nothing to play" });
                done("Nothing to play. Provide msg.items, or a recording in msg.audio_base64.");
                return;
            }

            let resolvedNodeId = "default";
            if (node.nodeId && node.nodeId.trim() !== "") {
                try {
                    resolvedNodeId = RED.util.evaluateNodeProperty(node.nodeId, node.nodeIdType, node, msg);
                } catch (err) {
                    node.status({ fill: "red", shape: "ring", text: "error evaluating node ID" });
                    done(`Failed to evaluate node ID property: ${err.message}`);
                    return;
                }
            }
            if (msg.node_id !== undefined) {
                resolvedNodeId = String(msg.node_id);
            } else if (msg.nodeId !== undefined) {
                resolvedNodeId = String(msg.nodeId);
            } else if (msg.room !== undefined) {
                resolvedNodeId = String(msg.room);
            }

            node.status({ fill: "blue", shape: "dot", text: `playing on ${resolvedNodeId}` });

            const role = msg.role !== undefined ? String(msg.role) : node.role;
            const loop = msg.loop !== undefined ? msg.loop : (node.loop && role === "alert" ? {} : undefined);
            const payload = {
                action: "play",
                // The flow's own name for it, by which gocalis stop ends it.
                request_id: msg.request_id,
                node_id: resolvedNodeId,
                items: items,
                role: role,
                loop: loop,
                max_seconds: msg.max_seconds,
                volume: msg.volume,
                fade_in_seconds: msg.fade_in_seconds,
                call_mode: (msg.call_mode !== undefined ? String(msg.call_mode) : node.callMode) || undefined,
                priority: msg.priority !== undefined ? parseInt(msg.priority) : node.priority
            };
            // It may wait its turn, or ring somebody, before it is heard.
            const longest = (Number(msg.max_seconds) || (loop ? 600 : 0)) * 1000 + 300000;

            try {
                const result = await node.server.request(payload, {
                    expectEvents: ["play_completed"],
                    timeoutMs: longest
                });

                msg.payload = result;
                msg.status = result.status;
                msg.node_id = result.node_id || resolvedNodeId;

                if (result.event === "error" || ["error", "unavailable", "refused"].includes(result.status)) {
                    // Why: "not_ready", "unanswered" (on a node somebody has to
                    // answer), "hung_up" (they left midway) or "call".
                    msg.reason = result.reason;
                    const why = result.message || result.reason || "error";
                    node.status(result.reason
                        ? { fill: "yellow", shape: "ring", text: result.reason.replace("_", " ") }
                        : { fill: "red", shape: "ring", text: why });
                    done(`Gocalis engine reported failure: ${why}`);
                    return;
                }

                // Told to stop ("gocalis stop"), or at its max_seconds: over as
                // well, and not an error.
                node.status(result.status === "success"
                    ? { fill: "green", shape: "dot", text: "finished" }
                    : { fill: "yellow", shape: "dot", text: result.status });
                send(msg);
                done();
            } catch (err) {
                node.status({ fill: "red", shape: "ring", text: "request failed" });
                done(`WebSocket request failed: ${err.message}`);
            }
        });
    }

    RED.nodes.registerType("gocalis-play", GocalisPlayNode);
}
