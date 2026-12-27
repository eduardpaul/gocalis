package audionode

// Sign is what a node shows the people in front of it about its turn.
type Sign string

const (
	// SignOff: nothing is going on, or the node is speaking, which is heard.
	SignOff Sign = "off"
	// SignListening: what is said now is heard.
	SignListening Sign = "listening"
	// SignThinking: the command was heard and its answer is on the way.
	SignThinking Sign = "thinking"
	// SignRefused: what sounded like the wake word was not taken for it. It is
	// shown for a moment, and SignOff is what follows it.
	SignRefused Sign = "refused"
)

// Indicator is implemented by the audio node of a device that can show a sign,
// with a light say.
type Indicator interface {
	// Indicate shows sign until the next one. It does not block.
	Indicate(sign Sign)
}
