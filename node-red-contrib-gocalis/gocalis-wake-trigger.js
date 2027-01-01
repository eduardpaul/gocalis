module.exports = function(RED) {
    // activity is the status for what a "node_state" event says the node does.
    function activity(m) {
        if (m.call) {
            return ["blue", "ring", m.call === "ringing" ? "ringing" : "in a call"];
        }
        switch (m.conversation && m.conversation.state) {
            case "listening": return ["yellow", "dot", "listening"];
            case "thinking":
            case "awaiting": return ["purple", "dot", "thinking"];
        }
        if (m.sounding && m.sounding.length > 0) {
            return ["blue", "dot", `sounding: ${m.sounding.join(", ")}`];
        }
        return ["green", "ring", "standby"];
    }

    function GocalisWakeTriggerNode(config) {
        RED.nodes.createNode(this, config);
        this.server = RED.nodes.getNode(config.server);
        this.nodeId = config.nodeId || "all";

        const node = this;

        if (node.server) {
            node.status({ fill: "blue", shape: "ring", text: "connecting..." });

            const eventHandler = (message) => {
                const msgNodeId = message.node_id || "default";
                if (node.nodeId !== "all" && node.nodeId !== msgNodeId) {
                    return;
                }

                // A single "wake" event is raised per trigger. Without AutoAsk it
                // carries only the device; with AutoAsk it additionally carries the
                // ASR result (transcription/speaker/status) and, optionally, a
                // base64 WAV recording. Port 1 always emits the wake/device info;
                // port 2 emits the captured command when AutoAsk data is present.
                if (message.event === "wake") {
                    const isAutoAsk = message.auto_ask === true;
                    node.status({ fill: "green", shape: "dot", text: `${msgNodeId}: wake heard` });

                    // in_call: the wake word was said while the node was in an
                    // intercom call (kws.wake_in_call on the server).
                    const inCall = message.in_call === true;
                    const wakeMsg = {
                        topic: "gocalis/wake",
                        node_id: msgNodeId,
                        conversation_id: message.conversation_id,
                        over: message.over,
                        in_call: inCall,
                        payload: {
                            event: "wake_detected",
                            node_id: msgNodeId,
                            keyword: message.keyword,
                            // What heard the wake word: "spotter" or
                            // "recognizer" (kws.asr_fallback on the server).
                            detector: message.detector,
                            auto_ask: isAutoAsk,
                            in_call: inCall,
                            timestamp: message.timestamp
                        }
                    };

                    // Without AutoAsk the event still carries a command when the
                    // recognizer heard one in the utterance with the wake word.
                    const heardWithWake = !isAutoAsk && typeof message.text === "string" && message.text !== "";
                    let commandMsg = null;
                    if (isAutoAsk || heardWithWake) {
                        commandMsg = {
                            topic: "gocalis/command",
                            status: message.status || "success",
                            transcription: message.text,
                            speaker: message.speaker,
                            node_id: msgNodeId,
                            // The answer repeats it (gocalis say and ask do).
                            conversation_id: message.conversation_id,
                            // What the node was sounding when it was called.
                            over: message.over,
                            in_call: inCall,
                            payload: {
                                event: "command_received",
                                node_id: msgNodeId,
                                in_call: inCall,
                                status: message.status || "success",
                                transcription: message.text,
                                speaker: message.speaker,
                                recording: message.recording,
                                sample_rate: message.sample_rate,
                                timestamp: message.timestamp
                            }
                        };
                    }

                    node.send([wakeMsg, commandMsg]);
                } else if (message.event === "node_state") {
                    const suffix = node.nodeId === "all" ? ` (${msgNodeId})` : "";
                    const [fill, shape, text] = activity(message);
                    node.status({ fill, shape, text: text + suffix });
                }
            };

            node.server.on('gocalis-event', eventHandler);

            node.status({ fill: "green", shape: "ring", text: "standby" });

            node.on('close', function() {
                if (node.server) {
                    node.server.removeListener('gocalis-event', eventHandler);
                }
            });
        } else {
            node.status({ fill: "red", shape: "ring", text: "missing config" });
        }
    }

    RED.nodes.registerType("gocalis-wake-trigger", GocalisWakeTriggerNode);
}
