module.exports = function(RED) {
    // Changes settings of a Gocalis node while Gocalis runs (the "set"
    // command: its wake word on or off) and passes on what Gocalis says
    // about its nodes: that one is up, that one is gone, and its settings
    // whenever they change.
    function GocalisSetNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);
        this.nodeId = (config.nodeId || "all").trim();
        this.settings = config.settings || "";

        const node = this;
        const nodeEvents = ["node_ready", "node_gone", "settings_changed"];

        if (!node.server) {
            node.status({ fill: "red", shape: "ring", text: "missing config" });
        } else {
            node.status({ fill: "grey", shape: "ring", text: "idle" });
        }

        // Output 2: the node events of the configured node (or of every node),
        // whoever caused them (this node, MQTT, the dashboard, a restart).
        const eventHandler = (message) => {
            if (!nodeEvents.includes(message.event)) {
                return;
            }
            if (node.nodeId !== "all" && node.nodeId !== message.node_id) {
                return;
            }
            const settings = message.settings || {};
            const wake = settings.wake === undefined ? "" : ` wake ${settings.wake ? "on" : "off"}`;
            node.status({
                fill: message.event === "node_gone" ? "grey" : "green",
                shape: "dot",
                text: `${message.node_id}: ${message.event}${wake}`.substring(0, 60)
            });
            node.send([null, {
                topic: `gocalis/node/${message.node_id}`,
                event: message.event,
                node_id: message.node_id,
                settings: settings,
                payload: message
            }]);
        };

        if (node.server) {
            node.server.on('gocalis-event', eventHandler);
        }

        node.on('input', function(msg, send, done) {
            send = send || function() { node.send.apply(node, arguments); };
            done = done || function(err) { if (err) { node.error(err, msg); } };

            if (!node.server) {
                node.status({ fill: "red", shape: "ring", text: "missing config" });
                done("Missing Gocalis configuration");
                return;
            }

            // The settings: the configured JSON object, with msg.settings on
            // top; a boolean msg.payload is the wake word, on or off.
            let settings = {};
            if (String(node.settings).trim() !== "") {
                try {
                    settings = JSON.parse(node.settings);
                } catch (err) {
                    node.status({ fill: "red", shape: "ring", text: "bad settings" });
                    done(`The configured settings are not valid JSON: ${err.message}`);
                    return;
                }
            }
            if (settings === null || typeof settings !== "object" || Array.isArray(settings)) {
                node.status({ fill: "red", shape: "ring", text: "bad settings" });
                done("The settings must be a JSON object");
                return;
            }
            if (msg.settings !== undefined) {
                if (msg.settings === null || typeof msg.settings !== "object" || Array.isArray(msg.settings)) {
                    done("msg.settings must be an object");
                    return;
                }
                settings = Object.assign({}, settings, msg.settings);
            } else if (typeof msg.payload === "boolean") {
                settings = Object.assign({}, settings, { wake: msg.payload });
            }
            if (Object.keys(settings).length === 0) {
                node.status({ fill: "red", shape: "ring", text: "no settings" });
                done("No settings: configure them, or send msg.settings or a boolean msg.payload");
                return;
            }

            const target = msg.node_id !== undefined ? String(msg.node_id) : node.nodeId;
            const payload = { action: "set", node_id: target || "all", settings: settings };
            if (!node.server.sendWS(payload)) {
                node.status({ fill: "red", shape: "ring", text: "not connected" });
                done("WebSocket not connected");
                return;
            }
            node.status({ fill: "blue", shape: "dot", text: `${payload.node_id}: sent` });
            msg.payload = payload;
            send([msg, null]);
            done();
        });

        node.on('close', function() {
            if (node.server) {
                node.server.removeListener('gocalis-event', eventHandler);
            }
        });
    }

    RED.nodes.registerType("gocalis-set", GocalisSetNode);
}
