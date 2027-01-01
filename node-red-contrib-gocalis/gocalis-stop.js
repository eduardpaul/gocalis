module.exports = function(RED) {
    // Cuts short what a Gocalis node (or every node) is saying, playing or
    // asking, or one playback (the "stop" and "play_stop" commands).
    function GocalisStopNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);
        this.nodeId = (config.nodeId || "all").trim();
        this.queued = !!config.queued;
        // Which of what sounds: "" is the topmost.
        this.layer = config.layer || "";

        const node = this;

        node.on('input', async function(msg, send, done) {
            send = send || function() { node.send.apply(node, arguments); };
            done = done || function(err) { if (err) { node.error(err, msg); } };

            if (!node.server) {
                node.status({ fill: "red", shape: "ring", text: "missing config" });
                done("Missing Gocalis configuration");
                return;
            }

            // What to stop, the most precise thing the message names: a playback;
            // with no layer asked for, what the wake word was said over; or what
            // the node sounds.
            const layer = msg.layer !== undefined ? String(msg.layer) : node.layer;
            const target = (msg.node_id !== undefined ? String(msg.node_id) : node.nodeId) || "all";
            let payload;
            if (msg.playback_id !== undefined || msg.request_id !== undefined) {
                payload = { action: "play_stop", playback_id: msg.playback_id, request_id: msg.request_id };
            } else if (msg.conversation_id !== undefined && layer === "") {
                payload = { action: "stop", conversation_id: msg.conversation_id, node_id: target };
            } else {
                payload = {
                    action: "stop",
                    node_id: target,
                    layer: layer || undefined,
                    queued: msg.queued !== undefined ? !!msg.queued : node.queued
                };
            }

            try {
                const result = await node.server.request(payload, {
                    expectEvents: ["stop_completed"],
                    timeoutMs: 10000
                });

                msg.payload = result;
                msg.node_id = target;

                if (result.event === "error") {
                    node.status({ fill: "red", shape: "ring", text: result.message || "error" });
                    done(`Gocalis engine reported failure: ${result.message || "error"}`);
                    return;
                }

                msg.stopped = result.stopped === true;
                msg.node_ids = result.node_ids || [];
                node.status(msg.stopped
                    ? { fill: "green", shape: "dot", text: `stopped: ${msg.node_ids.join(", ")}`.substring(0, 60) }
                    : { fill: "grey", shape: "dot", text: "nothing to stop" });
                send(msg);
                done();
            } catch (err) {
                node.status({ fill: "red", shape: "ring", text: "request failed" });
                done(`WebSocket request failed: ${err.message}`);
            }
        });
    }

    RED.nodes.registerType("gocalis-stop", GocalisStopNode);
}
