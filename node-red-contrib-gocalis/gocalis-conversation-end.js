module.exports = function(RED) {
    // Tells Gocalis that a command gets no spoken answer (the
    // "conversation_end" command): what it holds back for the answer goes on at
    // once.
    function GocalisConversationEndNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);

        const node = this;

        node.on('input', function(msg, send, done) {
            send = send || function() { node.send.apply(node, arguments); };
            done = done || function(err) { if (err) { node.error(err, msg); } };

            if (!node.server) {
                node.status({ fill: "red", shape: "ring", text: "missing config" });
                done("Missing Gocalis configuration");
                return;
            }
            if (!msg.conversation_id) {
                node.status({ fill: "yellow", shape: "ring", text: "no conversation" });
                done("msg.conversation_id is missing: it comes from gocalis wake and gocalis ask");
                return;
            }
            if (!node.server.sendWS({ action: "conversation_end", conversation_id: msg.conversation_id })) {
                node.status({ fill: "red", shape: "ring", text: "not connected" });
                done("WebSocket not connected");
                return;
            }
            node.status({ fill: "green", shape: "dot", text: "ended" });
            send(msg);
            done();
        });
    }

    RED.nodes.registerType("gocalis-conversation-end", GocalisConversationEndNode);
}
