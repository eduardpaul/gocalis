module.exports = function(RED) {
    // Cuts short what a Gocalis node (or every node) is saying, playing or
    // asking (the "stop" command).
    function GocalisStopNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);
        this.nodeId = (config.nodeId || "all").trim();
        this.queued = !!config.queued;

        const node = this;

        node.on('input', async function(msg, send, done) {
            send = send || function() { node.send.apply(node, arguments); };
            done = done || function(err) { if (err) { node.error(err, msg); } };

            if (!node.server) {
                node.status({ fill: "red", shape: "ring", text: "missing config" });
                done("Missing Gocalis configuration");
                return;
            }

            const target = (msg.node_id !== undefined ? String(msg.node_id) : node.nodeId) || "all";
            const payload = {
                action: "stop",
                node_id: target,
                queued: msg.queued !== undefined ? !!msg.queued : node.queued
            };

            try {
                const result = await node.server.request(payload, {
                    expectEvents: ["stop_completed"],
                    nodeId: target,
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
                    : { fill: "grey", shape: "dot", text: `${target}: nothing to stop` });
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
